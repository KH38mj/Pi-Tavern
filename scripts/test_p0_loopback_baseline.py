#!/usr/bin/env python3
"""Offline unit & negative regression tests for scripts/test-p0-loopback-baseline.py.

Verifies:
  1. Explicit SQLite connection closing across success and exception paths
     (prevents Windows `[WinError 32] pi-tavern.db` during temp dir cleanup)
     and strict temp-dir cleanup without ignoring deletion errors.
  2. Positive control: full 11-route / 22-packet / 11-tool / 11-commit / 7-case
     baseline passes.
  3. Independent negative regressions for every missing-evidence or tampered
     control:
       - Missing / wrong independent host tool_trace (0/11 or 1/11)
       - Packet 2 (or Packet 1) actual model changed to an unselected model
       - Per-packet provider / API / path mismatch or extra cross-route traffic
       - Tool correlation flag / call_id / mode mismatch
       - Stream drop with 0 upstream requests + transport_error, wrong fault,
         wrong model, or partial DB commit
       - Upstream 401 with 0 upstream requests + transport_error, non-401,
         wrong model, or partial DB commit
       - Local auth revocation distinguished from upstream 401 and requiring
         0 upstream packets after revocation
       - wrong_model / wrong_tool_correlation / cancel / strict_view rejecting
         transport_error, missing upstream evidence, or partial commits
       - Totals computed strictly from observed verified evidence, never
         inferred from expected counts or body commits.
"""
from __future__ import annotations

import importlib.util
from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest
from unittest import mock

SCRIPTS_DIR = Path(__file__).resolve().parent
FIXTURES_DIR = SCRIPTS_DIR / "fixtures"
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import p0_loopback_upstream as up  # noqa: E402


def _load_baseline_module():
    script_path = SCRIPTS_DIR / "test-p0-loopback-baseline.py"
    spec = importlib.util.spec_from_file_location("p0_loopback_baseline", script_path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


base = _load_baseline_module()


def _expected_path(spec: up.ProviderRouteSpec, bare_model: str) -> str:
    if spec.api == "google-generative-ai":
        return f"{spec.base_path}/models/{bare_model}{spec.expected_endpoint_suffix}"
    return f"{spec.base_path}{spec.expected_endpoint_suffix}"


def _make_valid_route_inputs(spec: up.ProviderRouteSpec, seq_base: int = 1) -> dict:
    bare_model = spec.preferred_models[0]
    selected_model = f"{spec.provider}/{bare_model}"
    path = _expected_path(spec, bare_model)
    call_id = up.make_tool_call_id(spec, seq_base)
    corr_mode = "unique_name_pair" if spec.api == "google-generative-ai" else "explicit_id"
    expected_reply = f"P0_VERIFIED[{spec.provider}]:{base.OLD_FLOOR_MARKER}"
    prov_recs = [
        {
            "seq": seq_base,
            "provider": spec.provider,
            "api": spec.api,
            "path": path,
            "model": bare_model,
            "authPresent": True,
            "status": 200,
            "action": "tool_call",
            "toolCallId": call_id,
            "toolResultCorrelated": False,
        },
        {
            "seq": seq_base + 1,
            "provider": spec.provider,
            "api": spec.api,
            "path": path,
            "model": bare_model,
            "authPresent": True,
            "status": 200,
            "action": "final_reply",
            "toolCallId": call_id,
            "toolResultCorrelated": True,
            "correlationMode": corr_mode,
        },
    ]
    stream_res = {
        "httpStatus": 200,
        "terminalType": "done",
        "terminalError": "",
        "deltaText": expected_reply,
        "toolTraces": [
            {
                "type": "tool_trace",
                "toolName": "recall_history",
                "toolTitle": "recall_history",
                "toolDetail": f"floor 1 {base.OLD_FLOOR_MARKER}",
            }
        ],
        "events": [],
    }
    return {
        "spec": spec,
        "selected_model": selected_model,
        "expected_bare": bare_model,
        "stream_res": stream_res,
        "prov_recs": prov_recs,
        "total_delta_recs": 2,
        "before_commits": 10,
        "after_commits": 11,
        "latest_body": expected_reply,
        "expected_reply": expected_reply,
    }


def _make_all_valid_routes() -> list[dict]:
    results = []
    for idx, spec in enumerate(up.P0_ROUTE_SPECS):
        inp = _make_valid_route_inputs(spec, seq_base=idx * 2 + 1)
        results.append(base.evaluate_route_result(**inp))
    return results


def _make_all_valid_failure_cases() -> list[dict]:
    corr_spec = up.SPECS_BY_PROVIDER["anthropic"]
    corr_model = corr_spec.preferred_models[0]
    corr_path = _expected_path(corr_spec, corr_model)

    drop_spec = up.SPECS_BY_PROVIDER["openai"]
    drop_model = drop_spec.preferred_models[0]
    drop_path = _expected_path(drop_spec, drop_model)

    cancel_spec = up.SPECS_BY_PROVIDER["deepseek"]
    cancel_model = cancel_spec.preferred_models[0]
    cancel_path = _expected_path(cancel_spec, cancel_model)

    rev_spec = up.SPECS_BY_PROVIDER["mistral"]
    rev_model = rev_spec.preferred_models[0]
    rev_path = _expected_path(rev_spec, rev_model)

    return [
        base.evaluate_wrong_model_case(
            stream_res={"httpStatus": 200, "terminalType": "error", "terminalError": "model not found"},
            total_delta=0,
            commit_delta=0,
            latest_unchanged=True,
        ),
        base.evaluate_wrong_tool_correlation_case(
            spec=corr_spec,
            expected_bare=corr_model,
            stream_res={
                "httpStatus": 200,
                "terminalType": "error",
                "toolTraces": [{"type": "tool_trace", "toolName": "recall_history"}],
            },
            prov_recs=[
                {"provider": corr_spec.provider, "api": corr_spec.api, "path": corr_path, "model": corr_model, "status": 200, "action": "tool_call"},
                {"provider": corr_spec.provider, "api": corr_spec.api, "path": corr_path, "model": corr_model, "status": 400, "action": "tool_correlation_mismatch_400"},
            ],
            total_delta=2,
            commit_delta=0,
            latest_unchanged=True,
        ),
        base.evaluate_stream_drop_case(
            spec=drop_spec,
            expected_bare=drop_model,
            stream_res={"httpStatus": 200, "terminalType": "error", "terminalError": "unexpected EOF"},
            prov_recs=[
                {
                    "provider": drop_spec.provider,
                    "api": drop_spec.api,
                    "path": drop_path,
                    "model": drop_model,
                    "status": 200,
                    "action": "stream_drop",
                    "partialDeltaEmitted": True,
                },
            ],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        ),
        base.evaluate_cancel_case(
            spec=cancel_spec,
            expected_bare=cancel_model,
            cancel_res={"httpStatus": 200, "sawUpstreamChunk": True},
            prov_recs=[
                {"provider": cancel_spec.provider, "api": cancel_spec.api, "path": cancel_path, "model": cancel_model, "status": 200, "action": "hold_for_cancel"},
            ],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        ),
        base.evaluate_upstream_auth_401_case(
            spec=rev_spec,
            expected_bare=rev_model,
            stream_res={"httpStatus": 200, "terminalType": "error", "terminalError": "401 unauthorized"},
            prov_recs=[
                {"provider": rev_spec.provider, "api": rev_spec.api, "path": rev_path, "model": rev_model, "status": 401, "action": "auth_revoked_401"},
            ],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        ),
        base.evaluate_strict_view_case(
            stream_res={"httpStatus": 403, "terminalType": "http_error"},
            total_delta=0,
            leaked_private=0,
            leaked_old_floor=0,
            commit_delta=0,
            latest_unchanged=True,
        ),
        base.evaluate_local_auth_revocation_case(
            models_status=200,
            provider_absent_from_models=True,
            stream_res={"httpStatus": 200, "terminalType": "error", "terminalError": "provider unavailable"},
            total_delta=0,
            commit_delta=0,
            latest_unchanged=True,
        ),
    ]


class TestP0LoopbackBaselineCleanup(unittest.TestCase):
    def test_sqlite_connections_closed_on_success_and_error(self) -> None:
        closed_flags: list[bool] = []
        real_connect = sqlite3.connect

        class TrackingConnection:
            def __init__(self, inner: sqlite3.Connection) -> None:
                self._inner = inner
                self.closed = False

            def __enter__(self):
                self._inner.__enter__()
                return self

            def __exit__(self, exc_type, exc, tb):
                return self._inner.__exit__(exc_type, exc, tb)

            def cursor(self, *args, **kwargs):
                return self._inner.cursor(*args, **kwargs)

            def commit(self):
                return self._inner.commit()

            def close(self):
                self.closed = True
                closed_flags.append(True)
                return self._inner.close()

        def tracked_connect(*args, **kwargs):
            return TrackingConnection(real_connect(*args, **kwargs))

        with tempfile.TemporaryDirectory(prefix="pt-p0-sqlite-test-") as tmp_str:
            data_dir = Path(tmp_str)
            db_path = data_dir / "pi-tavern.db"
            with mock.patch.object(base.sqlite3, "connect", side_effect=tracked_connect):
                with base._open_sqlite(db_path) as conn:
                    conn.cursor().execute(
                        "CREATE TABLE turns (id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT, role TEXT, content TEXT, created_at INTEGER)"
                    )
                    conn.cursor().execute(
                        "INSERT INTO turns (session_id, role, content, created_at) VALUES (?, ?, ?, ?)",
                        ("s1", "assistant", "hello", 1),
                    )
                cnt, latest = base._count_assistant_turns(data_dir, "s1")
                self.assertEqual((cnt, latest), (1, "hello"))
                self.assertEqual(base._count_partial_marker_turns(data_dir, "s1"), 0)

                # Verify connection is ALSO closed when an exception is raised inside _open_sqlite.
                with self.assertRaises(RuntimeError):
                    with base._open_sqlite(db_path) as conn:
                        conn.cursor().execute("SELECT 1")
                        raise RuntimeError("simulated failure")

            self.assertEqual(len(closed_flags), 4)
            self.assertTrue(all(closed_flags))

    def test_temp_dir_cleanup_does_not_ignore_errors(self) -> None:
        script_src = (SCRIPTS_DIR / "test-p0-loopback-baseline.py").read_text(encoding="utf-8")
        self.assertNotIn("ignore_cleanup_errors", script_src)
        self.assertNotIn("ignore_errors", script_src)


class TestP0LoopbackBaselineEvidence(unittest.TestCase):
    def test_valid_full_baseline_passes_with_exact_totals(self) -> None:
        routes = _make_all_valid_routes()
        failures = _make_all_valid_failure_cases()
        totals, ok = base.summarize_baseline_totals(routes, failures)
        self.assertTrue(ok)
        self.assertEqual(totals["routes"], 11)
        self.assertEqual(totals["loopbackRequests"], 22)
        self.assertEqual(totals["toolExecutions"], 11)
        self.assertEqual(totals["bodyCommits"], 11)

    def test_missing_tool_trace_fails_all_routes_and_zeroes_tool_executions(self) -> None:
        """Negative regression: removing all tool_trace events (0/11) must fail and report toolExecutions=0."""
        routes = []
        for idx, spec in enumerate(up.P0_ROUTE_SPECS):
            inp = _make_valid_route_inputs(spec, seq_base=idx * 2 + 1)
            inp["stream_res"]["toolTraces"] = []
            res = base.evaluate_route_result(**inp)
            self.assertEqual(res["status"], "fail", f"{spec.provider} should fail without tool_trace")
            self.assertFalse(res["toolTraceObserved"])
            self.assertFalse(res["toolExecuted"])
            self.assertTrue(res["dbCommitted"])
            self.assertIn("missing_independent_host_tool_trace", res["failureReasons"])
            routes.append(res)

        totals, ok = base.summarize_baseline_totals(routes, _make_all_valid_failure_cases())
        self.assertFalse(ok)
        self.assertEqual(totals["routes"], 0)
        self.assertEqual(totals["toolExecutions"], 0)
        self.assertEqual(totals["bodyCommits"], 11)

    def test_wrong_tool_name_in_trace_fails_route(self) -> None:
        spec = up.SPECS_BY_PROVIDER["deepseek"]
        inp = _make_valid_route_inputs(spec)
        inp["stream_res"]["toolTraces"] = [{"type": "tool_trace", "toolName": "card_lore"}]
        res = base.evaluate_route_result(**inp)
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["toolTraceObserved"])
        self.assertFalse(res["toolExecuted"])

    def test_packet2_unselected_model_fails_all_routes(self) -> None:
        """Negative regression: changing packet 2 actual model to unselected model (11/11) must fail."""
        routes = []
        for idx, spec in enumerate(up.P0_ROUTE_SPECS):
            inp = _make_valid_route_inputs(spec, seq_base=idx * 2 + 1)
            inp["prov_recs"][1]["model"] = "unselected-rogue-model-999"
            res = base.evaluate_route_result(**inp)
            self.assertEqual(res["status"], "fail", f"{spec.provider} should fail on packet-2 model mismatch")
            self.assertFalse(res["packetModelsMatch"])
            self.assertFalse(res["toolExecuted"])
            routes.append(res)

        totals, ok = base.summarize_baseline_totals(routes, _make_all_valid_failure_cases())
        self.assertFalse(ok)
        self.assertEqual(totals["routes"], 0)
        self.assertEqual(totals["toolExecutions"], 0)

    def test_packet1_unselected_model_fails_route(self) -> None:
        spec = up.SPECS_BY_PROVIDER["openai"]
        inp = _make_valid_route_inputs(spec)
        inp["prov_recs"][0]["model"] = "wrong-step1-model"
        res = base.evaluate_route_result(**inp)
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["packetModelsMatch"])

    def test_packet_route_or_cross_route_mismatch_fails(self) -> None:
        spec = up.SPECS_BY_PROVIDER["anthropic"]

        # Packet 2 wrong provider
        inp1 = _make_valid_route_inputs(spec)
        inp1["prov_recs"][1]["provider"] = "minimax"
        self.assertEqual(base.evaluate_route_result(**inp1)["status"], "fail")

        # Packet 2 wrong path
        inp2 = _make_valid_route_inputs(spec)
        inp2["prov_recs"][1]["path"] = "/openai/v1/responses"
        self.assertEqual(base.evaluate_route_result(**inp2)["status"], "fail")

        # Extra request hit another route (total_delta_recs != 2)
        inp3 = _make_valid_route_inputs(spec)
        inp3["total_delta_recs"] = 3
        self.assertEqual(base.evaluate_route_result(**inp3)["status"], "fail")

        # Packet 1 or Packet 2 missing authPresent
        inp4 = _make_valid_route_inputs(spec)
        inp4["prov_recs"][0]["authPresent"] = False
        self.assertEqual(base.evaluate_route_result(**inp4)["status"], "fail")

        inp5 = _make_valid_route_inputs(spec)
        inp5["prov_recs"][1]["authPresent"] = False
        self.assertEqual(base.evaluate_route_result(**inp5)["status"], "fail")

        # Google exact path mismatch (wrong model in path)
        g_spec = up.SPECS_BY_PROVIDER["google"]
        inp6 = _make_valid_route_inputs(g_spec)
        inp6["prov_recs"][1]["path"] = "/google/v1beta/models/other-model:streamGenerateContent"
        self.assertEqual(base.evaluate_route_result(**inp6)["status"], "fail")

    def test_tool_correlation_id_and_mode_mismatches_fail(self) -> None:
        # Step 2 toolCallId differs from step 1 toolCallId
        spec = up.SPECS_BY_PROVIDER["openai"]
        inp1 = _make_valid_route_inputs(spec)
        inp1["prov_recs"][1]["toolCallId"] = "p0call_different_9999"
        self.assertEqual(base.evaluate_route_result(**inp1)["status"], "fail")

        # Non-Google provider using unique_name_pair is rejected
        inp2 = _make_valid_route_inputs(spec)
        inp2["prov_recs"][1]["correlationMode"] = "unique_name_pair"
        self.assertEqual(base.evaluate_route_result(**inp2)["status"], "fail")

        # Mistral call_id != 9 chars is rejected
        m_spec = up.SPECS_BY_PROVIDER["mistral"]
        inp3 = _make_valid_route_inputs(m_spec)
        inp3["prov_recs"][0]["toolCallId"] = "too_long_mistral_id"
        inp3["prov_recs"][1]["toolCallId"] = "too_long_mistral_id"
        self.assertEqual(base.evaluate_route_result(**inp3)["status"], "fail")

    def test_stream_drop_without_request_and_transport_error_fails(self) -> None:
        """Negative regression: stream_drop with 0 upstream requests + transport_error must fail."""
        spec = up.SPECS_BY_PROVIDER["openai"]
        model = spec.preferred_models[0]
        res = base.evaluate_stream_drop_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 0, "terminalType": "transport_error", "terminalError": "connection refused"},
            prov_recs=[],
            total_delta=0,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        )
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["triggeredStreamDrop"])

        # Overall baseline must fail when stream_drop fails.
        failures = [f if f["case"] != "stream_drop" else res for f in _make_all_valid_failure_cases()]
        _, ok = base.summarize_baseline_totals(_make_all_valid_routes(), failures)
        self.assertFalse(ok)

    def test_stream_drop_wrong_model_wrong_action_or_partial_commit_fails(self) -> None:
        spec = up.SPECS_BY_PROVIDER["openai"]
        model = spec.preferred_models[0]
        path = _expected_path(spec, model)

        # Wrong model on upstream packet
        res_model = base.evaluate_stream_drop_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            prov_recs=[{"provider": spec.provider, "api": spec.api, "path": path, "model": "wrong-model", "status": 200, "action": "stream_drop", "partialDeltaEmitted": True}],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        )
        self.assertEqual(res_model["status"], "fail")

        # Wrong upstream action (not stream_drop)
        res_action = base.evaluate_stream_drop_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            prov_recs=[{"provider": spec.provider, "api": spec.api, "path": path, "model": model, "status": 200, "action": "final_reply", "partialDeltaEmitted": True}],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        )
        self.assertEqual(res_action["status"], "fail")

        # Partial delta not emitted on receiver
        res_no_delta = base.evaluate_stream_drop_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            prov_recs=[{"provider": spec.provider, "api": spec.api, "path": path, "model": model, "status": 200, "action": "stream_drop", "partialDeltaEmitted": False}],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        )
        self.assertEqual(res_no_delta["status"], "fail")

        # Partial commit present in DB
        res_partial = base.evaluate_stream_drop_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            prov_recs=[{"provider": spec.provider, "api": spec.api, "path": path, "model": model, "status": 200, "action": "stream_drop", "partialDeltaEmitted": True}],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=1,
        )
        self.assertEqual(res_partial["status"], "fail")
        self.assertFalse(res_partial["noPartialCommit"])

    def test_upstream_auth_401_without_request_and_transport_error_fails(self) -> None:
        """Negative regression: upstream_auth_401 with 0 upstream requests + transport_error must fail."""
        spec = up.SPECS_BY_PROVIDER["mistral"]
        model = spec.preferred_models[0]
        res = base.evaluate_upstream_auth_401_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 0, "terminalType": "transport_error", "terminalError": "connection refused"},
            prov_recs=[],
            total_delta=0,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        )
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["triggeredUpstream401"])

        failures = [f if f["case"] != "upstream_auth_401" else res for f in _make_all_valid_failure_cases()]
        _, ok = base.summarize_baseline_totals(_make_all_valid_routes(), failures)
        self.assertFalse(ok)

    def test_upstream_auth_401_non_401_wrong_model_or_partial_commit_fails(self) -> None:
        spec = up.SPECS_BY_PROVIDER["mistral"]
        model = spec.preferred_models[0]
        path = _expected_path(spec, model)

        # Upstream returned 500 instead of 401
        res_500 = base.evaluate_upstream_auth_401_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            prov_recs=[{"provider": spec.provider, "api": spec.api, "path": path, "model": model, "status": 500, "action": "server_error"}],
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
            partial_marker_turns=0,
        )
        self.assertEqual(res_500["status"], "fail")

        # Partial commit occurred
        res_commit = base.evaluate_upstream_auth_401_case(
            spec=spec,
            expected_bare=model,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            prov_recs=[{"provider": spec.provider, "api": spec.api, "path": path, "model": model, "status": 401, "action": "auth_revoked_401"}],
            total_delta=1,
            commit_delta=1,
            latest_unchanged=False,
            partial_marker_turns=0,
        )
        self.assertEqual(res_commit["status"], "fail")

    def test_local_auth_revocation_requires_zero_packets_and_non_transport_error(self) -> None:
        # Sent a packet after local revocation -> must fail
        res_sent = base.evaluate_local_auth_revocation_case(
            models_status=200,
            provider_absent_from_models=True,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            total_delta=1,
            commit_delta=0,
            latest_unchanged=True,
        )
        self.assertEqual(res_sent["status"], "fail")

        # Provider still present in /api/pi/models -> must fail
        res_present = base.evaluate_local_auth_revocation_case(
            models_status=200,
            provider_absent_from_models=False,
            stream_res={"httpStatus": 200, "terminalType": "error"},
            total_delta=0,
            commit_delta=0,
            latest_unchanged=True,
        )
        self.assertEqual(res_present["status"], "fail")

        # Client transport_error -> must fail
        res_transport = base.evaluate_local_auth_revocation_case(
            models_status=200,
            provider_absent_from_models=True,
            stream_res={"httpStatus": 0, "terminalType": "transport_error"},
            total_delta=0,
            commit_delta=0,
            latest_unchanged=True,
        )
        self.assertEqual(res_transport["status"], "fail")

    def test_other_failure_cases_reject_transport_error_and_missing_evidence(self) -> None:
        # wrong_model rejects transport_error
        self.assertEqual(
            base.evaluate_wrong_model_case(
                stream_res={"httpStatus": 0, "terminalType": "transport_error"},
                total_delta=0,
                commit_delta=0,
                latest_unchanged=True,
            )["status"],
            "fail",
        )

        # wrong_tool_correlation rejects missing tool_trace
        corr_spec = up.SPECS_BY_PROVIDER["anthropic"]
        corr_model = corr_spec.preferred_models[0]
        corr_path = _expected_path(corr_spec, corr_model)
        self.assertEqual(
            base.evaluate_wrong_tool_correlation_case(
                spec=corr_spec,
                expected_bare=corr_model,
                stream_res={"httpStatus": 200, "terminalType": "error", "toolTraces": []},
                prov_recs=[
                    {"provider": corr_spec.provider, "api": corr_spec.api, "path": corr_path, "model": corr_model, "status": 200, "action": "tool_call"},
                    {"provider": corr_spec.provider, "api": corr_spec.api, "path": corr_path, "model": corr_model, "status": 400, "action": "tool_correlation_mismatch_400"},
                ],
                total_delta=2,
                commit_delta=0,
                latest_unchanged=True,
            )["status"],
            "fail",
        )

        # cancel rejects missing upstream hold_for_cancel packet
        cancel_spec = up.SPECS_BY_PROVIDER["deepseek"]
        cancel_model = cancel_spec.preferred_models[0]
        self.assertEqual(
            base.evaluate_cancel_case(
                spec=cancel_spec,
                expected_bare=cancel_model,
                cancel_res={"httpStatus": 200, "sawUpstreamChunk": True},
                prov_recs=[],
                total_delta=0,
                commit_delta=0,
                latest_unchanged=True,
                partial_marker_turns=0,
            )["status"],
            "fail",
        )

        # strict_view rejects any leak or non-403
        self.assertEqual(
            base.evaluate_strict_view_case(
                stream_res={"httpStatus": 403, "terminalType": "http_error"},
                total_delta=0,
                leaked_private=1,
                leaked_old_floor=0,
                commit_delta=0,
                latest_unchanged=True,
            )["status"],
            "fail",
        )

    def test_totals_fail_if_any_required_failure_case_omitted(self) -> None:
        routes = _make_all_valid_routes()
        failures = [f for f in _make_all_valid_failure_cases() if f["case"] != "local_auth_revocation"]
        _, ok = base.summarize_baseline_totals(routes, failures)
        self.assertFalse(ok)


if __name__ == "__main__":
    unittest.main()
