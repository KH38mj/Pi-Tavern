#!/usr/bin/env python3
"""Offline unit tests for the shared P0/P3/P5 loopback upstream receiver.

Runs with 0 external requests, $0 cost, and no Pi runtime dependency.
Verifies all 5 Pi APIs and all 11 native providers, strict tool correlation,
fault injections (stream drop, cancel hold, auth revocation), custom P3/P5
validator/responder hooks, and sanitized recording.
"""
from __future__ import annotations

import json
from pathlib import Path
import sys
import threading
import unittest
import urllib.error
import urllib.request

SCRIPTS_DIR = Path(__file__).resolve().parent
FIXTURES_DIR = SCRIPTS_DIR / "fixtures"
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import p0_loopback_upstream as up  # noqa: E402

OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def _post_raw(url: str, payload: dict, headers: dict[str, str] | None = None, timeout: float = 5.0) -> tuple[int, str]:
    raw = json.dumps(payload).encode("utf-8")
    req_headers = {"Content-Type": "application/json"}
    if headers:
        req_headers.update(headers)
    req = urllib.request.Request(url, data=raw, headers=req_headers, method="POST")
    try:
        with OPENER.open(req, timeout=timeout) as resp:
            return resp.status, resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        return exc.code, exc.read().decode("utf-8", errors="replace")


def _endpoint_for(base_url: str, spec: up.ProviderRouteSpec, model: str) -> str:
    if spec.api == "google-generative-ai":
        return f"{base_url}{spec.base_path}/models/{model}:streamGenerateContent?alt=sse"
    return f"{base_url}{spec.base_path}{spec.expected_endpoint_suffix}"


def _step1_payload(spec: up.ProviderRouteSpec, model: str) -> tuple[dict, dict[str, str]]:
    key = up.fake_api_key_for(spec.provider)
    if spec.api in ("openai-completions", "mistral-conversations"):
        return (
            {
                "model": model,
                "messages": [{"role": "user", "content": "Recall floor 1"}],
                "tools": [{"type": "function", "function": {"name": "recall_history"}}],
            },
            {"Authorization": f"Bearer {key}"},
        )
    if spec.api == "openai-responses":
        return (
            {
                "model": model,
                "input": [{"role": "user", "content": [{"type": "input_text", "text": "Recall floor 1"}]}],
                "tools": [{"type": "function", "name": "recall_history"}],
            },
            {"Authorization": f"Bearer {key}"},
        )
    if spec.api == "anthropic-messages":
        return (
            {
                "model": model,
                "messages": [{"role": "user", "content": "Recall floor 1"}],
                "tools": [{"name": "recall_history", "input_schema": {"type": "object"}}],
            },
            {"x-api-key": key},
        )
    if spec.api == "google-generative-ai":
        return (
            {
                "contents": [{"role": "user", "parts": [{"text": "Recall floor 1"}]}],
                "tools": [{"functionDeclarations": [{"name": "recall_history"}]}],
            },
            {"x-goog-api-key": key},
        )
    raise AssertionError(f"unexpected api: {spec.api}")


def _step2_payload(spec: up.ProviderRouteSpec, model: str, call_id: str, tool_output: str) -> tuple[dict, dict[str, str]]:
    key = up.fake_api_key_for(spec.provider)
    if spec.api in ("openai-completions", "mistral-conversations"):
        return (
            {
                "model": model,
                "messages": [
                    {"role": "user", "content": "Recall floor 1"},
                    {"role": "tool", "tool_call_id": call_id, "content": tool_output},
                ],
            },
            {"Authorization": f"Bearer {key}"},
        )
    if spec.api == "openai-responses":
        return (
            {
                "model": model,
                "input": [
                    {"type": "function_call_output", "call_id": call_id, "output": tool_output},
                ],
            },
            {"Authorization": f"Bearer {key}"},
        )
    if spec.api == "anthropic-messages":
        return (
            {
                "model": model,
                "messages": [
                    {
                        "role": "user",
                        "content": [{"type": "tool_result", "tool_use_id": call_id, "content": tool_output}],
                    }
                ],
            },
            {"x-api-key": key},
        )
    if spec.api == "google-generative-ai":
        return (
            {
                "contents": [
                    {
                        "role": "user",
                        "parts": [
                            {
                                "functionResponse": {
                                    "id": call_id,
                                    "name": "recall_history",
                                    "response": {"output": tool_output},
                                }
                            }
                        ],
                    }
                ],
            },
            {"x-goog-api-key": key},
        )
    raise AssertionError(f"unexpected api: {spec.api}")


class TestP0LoopbackUpstream(unittest.TestCase):
    def test_catalog_covers_5_apis_and_11_providers(self) -> None:
        self.assertEqual(len(up.P0_ROUTE_SPECS), 11)
        apis = {s.api for s in up.P0_ROUTE_SPECS}
        self.assertEqual(
            apis,
            {
                "openai-completions",
                "openai-responses",
                "anthropic-messages",
                "google-generative-ai",
                "mistral-conversations",
            },
        )
        models_doc = up.build_isolated_models_json("http://127.0.0.1:18080")
        self.assertEqual(set(models_doc["providers"].keys()), {s.provider for s in up.P0_ROUTE_SPECS})
        for prov, entry in models_doc["providers"].items():
            # Only baseUrl and apiKey are replaced; native models/api remain intact in Pi.
            self.assertEqual(set(entry.keys()), {"baseUrl", "apiKey"})
            self.assertTrue(entry["baseUrl"].startswith("http://127.0.0.1:18080/"))

    def test_all_11_providers_two_step_recall_and_correlation(self) -> None:
        with up.P0LoopbackUpstream() as srv:
            for spec in up.P0_ROUTE_SPECS:
                marker = f"MARKER-{spec.provider}"
                model = spec.preferred_models[0]
                srv.set_scenario(
                    spec.provider,
                    up.TurnScenario(
                        mode="recall_and_reply",
                        expected_marker=marker,
                        expected_api_key=up.fake_api_key_for(spec.provider),
                    ),
                )
                url = _endpoint_for(srv.base_url, spec, model)

                p1, h1 = _step1_payload(spec, model)
                st1, body1 = _post_raw(url, p1, h1)
                self.assertEqual(st1, 200, f"{spec.provider} step 1 failed: {body1}")
                self.assertIn("recall_history", body1)

                recs = srv.records(spec.provider)
                self.assertEqual(len(recs), 1)
                call_id = recs[0]["toolCallId"]
                self.assertTrue(call_id)
                if spec.api == "mistral-conversations":
                    self.assertEqual(len(call_id), 9)

                p2, h2 = _step2_payload(spec, model, call_id, f"Floor 1 archive: {marker}")
                st2, body2 = _post_raw(url, p2, h2)
                self.assertEqual(st2, 200, f"{spec.provider} step 2 failed: {body2}")
                self.assertIn(marker, body2)

                recs = srv.records(spec.provider)
                self.assertEqual(len(recs), 2)
                self.assertEqual(recs[1]["action"], "final_reply")
                self.assertTrue(recs[1]["toolResultCorrelated"])
                self.assertEqual(recs[1]["model"], model)
                # Ensure fake api key is never leaked into sanitized records.
                self.assertNotIn(up.fake_api_key_for(spec.provider), json.dumps(recs))

            self.assertEqual(srv.record_count(), 22)

    def test_wrong_tool_correlation_and_missing_marker_return_400(self) -> None:
        with up.P0LoopbackUpstream() as srv:
            spec = up.SPECS_BY_PROVIDER["anthropic"]
            model = spec.preferred_models[0]
            srv.set_scenario(spec.provider, up.TurnScenario(mode="recall_and_reply", expected_marker="SECRET_MARK"))
            url = _endpoint_for(srv.base_url, spec, model)

            p1, h1 = _step1_payload(spec, model)
            st1, _ = _post_raw(url, p1, h1)
            self.assertEqual(st1, 200)

            # Wrong call_id -> 400
            p2_bad, h2 = _step2_payload(spec, model, "wrong_id_999", "Floor 1: SECRET_MARK")
            st2, body2 = _post_raw(url, p2_bad, h2)
            self.assertEqual(st2, 400)
            self.assertIn("tool correlation mismatch", body2)

            # Re-run step 1, then send matching call_id without marker -> 400
            st1b, _ = _post_raw(url, p1, h1)
            self.assertEqual(st1b, 200)
            call_id = srv.records(spec.provider)[-1]["toolCallId"]
            p2_nomark, h2 = _step2_payload(spec, model, call_id, "Floor 1: unrelated text")
            st2b, body2b = _post_raw(url, p2_nomark, h2)
            self.assertEqual(st2b, 400)
            self.assertIn("missing expected synthetic marker", body2b)

    def test_stream_drop_and_auth_revoked_and_cancel_hold(self) -> None:
        with up.P0LoopbackUpstream() as srv:
            spec = up.SPECS_BY_PROVIDER["openai"]
            model = spec.preferred_models[0]
            url = _endpoint_for(srv.base_url, spec, model)
            p1, h1 = _step1_payload(spec, model)

            # Stream drop: emits partial text without response.completed.
            srv.set_scenario(spec.provider, up.TurnScenario(mode="stream_drop"))
            st, body = _post_raw(url, p1, h1)
            self.assertEqual(st, 200)
            self.assertIn("P0_PARTIAL_SHOULD_NOT_COMMIT", body)
            self.assertNotIn("response.completed", body)

            # Auth revoked: returns 401.
            srv.set_scenario(spec.provider, up.TurnScenario(mode="auth_revoked"))
            st, _ = _post_raw(url, p1, h1)
            self.assertEqual(st, 401)

            # Hold for cancel: signals first_chunk_sent_event then exits when release_event is set.
            sent = threading.Event()
            rel = threading.Event()
            srv.set_scenario(
                spec.provider,
                up.TurnScenario(mode="hold_for_cancel", hold_seconds=5.0, first_chunk_sent_event=sent, release_event=rel),
            )
            result: list[tuple[int, str]] = []
            t = threading.Thread(target=lambda: result.append(_post_raw(url, p1, h1, timeout=5.0)))
            t.start()
            self.assertTrue(sent.wait(timeout=3.0))
            rel.set()
            t.join(timeout=3.0)
            self.assertEqual(len(result), 1)
            self.assertEqual(result[0][0], 200)
            self.assertNotIn("response.completed", result[0][1])

    def test_extensible_p3_strict_validator_hook(self) -> None:
        def reject_seed_on_anthropic(spec, req_info, raw_body, headers):
            if spec.api == "anthropic-messages" and "seed" in raw_body:
                return 400, {"error": {"message": "seed is not supported on anthropic-messages"}}
            return None

        with up.P0LoopbackUpstream(request_validator=reject_seed_on_anthropic) as srv:
            spec = up.SPECS_BY_PROVIDER["anthropic"]
            model = spec.preferred_models[0]
            url = _endpoint_for(srv.base_url, spec, model)
            p1, h1 = _step1_payload(spec, model)
            p1["seed"] = 123
            st, body = _post_raw(url, p1, h1)
            self.assertEqual(st, 400)
            self.assertIn("seed is not supported", body)


    def test_google_idless_unique_name_pair_and_wrong_name_rejected(self) -> None:
        with up.P0LoopbackUpstream() as srv:
            spec = up.SPECS_BY_PROVIDER["google"]
            model = "gemini-2.5-flash"
            marker = "MARKER-GEMINI-IDLESS"
            srv.set_scenario(spec.provider, up.TurnScenario(mode="recall_and_reply", expected_marker=marker))
            url = _endpoint_for(srv.base_url, spec, model)

            p1, h1 = _step1_payload(spec, model)
            st1, _ = _post_raw(url, p1, h1)
            self.assertEqual(st1, 200)

            # Gemini <3 omits functionResponse.id; unique matching name + marker succeeds.
            p2_ok = {
                "contents": [{
                    "role": "user",
                    "parts": [{"functionResponse": {"name": "recall_history", "response": {"output": f"Floor 1: {marker}"}}}],
                }],
            }
            st2, body2 = _post_raw(url, p2_ok, h1)
            self.assertEqual(st2, 200)
            self.assertIn(marker, body2)
            self.assertEqual(srv.records(spec.provider)[-1]["correlationMode"], "unique_name_pair")

            # Re-run step 1, then send mismatched functionResponse.name -> 400.
            st1b, _ = _post_raw(url, p1, h1)
            self.assertEqual(st1b, 200)
            p2_bad_name = {
                "contents": [{
                    "role": "user",
                    "parts": [{"functionResponse": {"name": "wrong_tool", "response": {"output": f"Floor 1: {marker}"}}}],
                }],
            }
            st2b, _ = _post_raw(url, p2_bad_name, h1)
            self.assertEqual(st2b, 400)


if __name__ == "__main__":
    unittest.main()
