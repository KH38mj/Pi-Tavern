#!/usr/bin/env python3
"""W9-6 Gated Recall Pilot & Five Paired Scenarios ("旧港邮局") CLI.

Independent, offline-by-default evaluation entrypoint supporting 3 modes:
  1. preflight (DEFAULT when invoked with no arguments):
     Builds and prints a reviewable frozen plan (0 network requests, $0 cost).
     Lists missing live parameters as explicit blockers (never auto-probes).
  2. rehearsal:
     Runs the 5-question x 3-group (15-turn) Old Harbor Post Office pilot over
     local loopback via the real POST /api/chat/stream endpoint, w9eval budget
     guard, cross-process meter, and loopback gateway (0 external requests).
  3. live:
     Explicit maintainer-authorized execution using the exact same scheduler,
     POST /api/chat/stream, budget guard, meter, gateway, and reporting pipeline
     (swapping ONLY the terminal upstream). Fails closed with 0 outbound packets
     if authorization is missing, expired, revoked, or plan-mismatched.
"""
from __future__ import annotations

import argparse
import copy
import datetime
import hashlib
import http.server
import json
import os
from pathlib import Path
import random
import re
import secrets
import shutil
import sqlite3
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
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import w9_recall_synth as synth  # noqa: E402
import w9_experiment_matrix as w9mat  # noqa: E402
import w9_old_harbor_synth as harbor  # noqa: E402
import w9_pilot_meter as pmeter  # noqa: E402

HEADER_EVAL_TOKEN = "X-Pi-Tavern-W9-Eval-Token"
HEADER_EVAL_GROUP = "X-Pi-Tavern-W9-Eval-Group"
HEADER_EVAL_BUDGET = "X-Pi-Tavern-W9-Eval-Budget"
HEADER_EVAL_VIEW = "X-Pi-Tavern-W9-Eval-View"

ENV_LIVE_API_KEY = "W9_PILOT_LIVE_API_KEY"

DEFAULT_SYNTHETIC_PRICE_TABLE = {
    "version": "w9-6-synthetic-rehearsal-v1",
    "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
    "input_per_million_usd": 1.0,
    "output_per_million_usd": 3.0,
    "cache_read_per_million_usd": 0.25,
    "cache_write_per_million_usd": 1.25,
    "surcharge_max_usd": 0.0,
    "require_cost_bound": True,
}

DEFAULT_REQUEST_UPPER_BOUND = {
    "max_input_tokens": 49152,
    "max_output_tokens": 1024,
    "max_prefix_tokens": 16384,
    "has_inline_media": False,
}


def git_head_commit(repo_root: Path) -> str:
    try:
        out = subprocess.check_output(
            ["git", "rev-parse", "--short", "HEAD"],
            cwd=str(repo_root),
            stderr=subprocess.DEVNULL,
            text=True,
        ).strip()
        return out or "unknown"
    except Exception:
        return "unknown"


def _flatten_text(value) -> str:
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return "\n".join(_flatten_text(item) for item in value)
    if isinstance(value, dict):
        parts = []
        for k in ("text", "content", "value", "output", "arguments"):
            if k in value and value[k] is not None:
                parts.append(_flatten_text(value[k]))
        return "\n".join(p for p in parts if p)
    return ""


def _extract_packet_details(body: dict) -> dict:
    parts: list[str] = []
    tool_results_by_id: dict[str, str] = {}
    declared_tools: list[str] = []
    tool_descriptions_text: list[str] = []

    if isinstance(body.get("instructions"), str):
        parts.append(body["instructions"])

    for msg in body.get("messages") or []:
        if not isinstance(msg, dict):
            continue
        role = str(msg.get("role", ""))
        txt = _flatten_text(msg.get("content"))
        if txt:
            parts.append(txt)
        if role in ("tool", "toolResult"):
            cid = str(msg.get("tool_call_id") or msg.get("call_id") or "")
            if cid:
                tool_results_by_id[cid] = txt

    for item in body.get("input") or []:
        if not isinstance(item, dict):
            continue
        itype = str(item.get("type", ""))
        if itype == "function_call_output":
            cid = str(item.get("call_id") or "")
            out_txt = _flatten_text(item.get("output"))
            parts.append(out_txt)
            if cid:
                tool_results_by_id[cid] = out_txt
        else:
            txt = _flatten_text(item.get("content"))
            if txt:
                parts.append(txt)

    for td in body.get("tools") or []:
        if not isinstance(td, dict):
            continue
        fn = td.get("function") if isinstance(td.get("function"), dict) else td
        name = str(fn.get("name") or "")
        desc = str(fn.get("description") or "")
        if name:
            declared_tools.append(name)
        if desc:
            tool_descriptions_text.append(desc)

    combined = "\n".join(parts)
    cue_match = re.search(r'<w9_visible_cue\s+source="([^"]+)">(.*?)</w9_visible_cue>', combined, re.DOTALL)
    return {
        "text": combined,
        "declared_tools": declared_tools,
        "tool_descriptions_text": "\n".join(tool_descriptions_text),
        "tool_results_by_id": tool_results_by_id,
        "d_cue_present": bool(cue_match),
        "d_cue_source": cue_match.group(1) if cue_match else None,
        "d_cue_bytes": len(cue_match.group(0).encode("utf-8")) if cue_match else 0,
    }


def _allowed_paths_for_protocol(protocol: str) -> tuple[str, ...]:
    """Return the strict protocol-pinned gateway path allowlist (no /v1/models or cross-protocol fallback)."""
    if protocol == "openai-completions":
        return ("/v1/chat/completions",)
    if protocol == "openai-responses":
        return ("/v1/responses",)
    raise ValueError(f"unsupported frozen protocol: {protocol!r}")


def _parse_upstream_sse_response(raw_text: str) -> dict:
    """Parse tool calls and upstream-reported usage from captured OpenAI Chat Completions or Responses SSE."""
    calls_by_idx: dict[int, dict] = {}
    responses_calls: list[dict] = []
    usage: dict | None = None
    content_parts: list[str] = []
    for line in raw_text.splitlines():
        line = line.strip()
        if not line.startswith("data:"):
            continue
        payload_str = line[5:].strip()
        if payload_str == "[DONE]" or not payload_str:
            continue
        try:
            obj = json.loads(payload_str)
        except Exception:
            continue
        if not isinstance(obj, dict):
            continue

        # OpenAI /v1/responses SSE events
        ev_type = obj.get("type")
        if ev_type == "response.output_text.delta":
            delta_txt = obj.get("delta")
            if isinstance(delta_txt, str):
                content_parts.append(delta_txt)
            continue
        if ev_type == "response.output_item.done":
            item = obj.get("item")
            if isinstance(item, dict) and item.get("type") == "function_call":
                raw_args = item.get("arguments")
                if isinstance(raw_args, str):
                    args_str = raw_args
                elif raw_args is not None:
                    args_str = json.dumps(raw_args, ensure_ascii=False)
                else:
                    args_str = ""
                responses_calls.append({
                    "call_id": str(item.get("call_id") or item.get("id") or ""),
                    "name": str(item.get("name") or ""),
                    "arguments": args_str,
                })
            continue
        if ev_type == "response.completed":
            resp_obj = obj.get("response")
            if isinstance(resp_obj, dict) and isinstance(resp_obj.get("usage"), dict):
                usage = dict(resp_obj["usage"])
            continue

        # OpenAI /v1/chat/completions SSE events
        if isinstance(obj.get("usage"), dict):
            usage = obj["usage"]
        for ch in obj.get("choices") or []:
            delta = ch.get("delta") if isinstance(ch, dict) else None
            if not isinstance(delta, dict):
                continue
            if isinstance(delta.get("content"), str):
                content_parts.append(delta["content"])
            for tc in delta.get("tool_calls") or []:
                if not isinstance(tc, dict):
                    continue
                idx = int(tc.get("index", 0))
                slot = calls_by_idx.setdefault(idx, {"call_id": "", "name": "", "arguments": ""})
                if tc.get("id"):
                    slot["call_id"] = str(tc["id"])
                fn = tc.get("function") or {}
                if fn.get("name"):
                    slot["name"] += str(fn["name"])
                if fn.get("arguments"):
                    slot["arguments"] += str(fn["arguments"])
    return {
        "tool_calls": [calls_by_idx[i] for i in sorted(calls_by_idx.keys())] + responses_calls,
        "usage": usage,
        "content": "".join(content_parts),
    }


def _extract_cache_usage_field(usage: dict | None, field: str) -> int | str:
    """Return integer cache tokens ONLY when explicitly reported by upstream; otherwise 'unknown'."""
    if not isinstance(usage, dict):
        return "unknown"
    if field == "cache_read":
        for details_key in ("prompt_tokens_details", "input_tokens_details"):
            details = usage.get(details_key)
            if isinstance(details, dict):
                v = details.get("cached_tokens")
                if isinstance(v, int) and not isinstance(v, bool):
                    return v
        for k in ("cache_read_input_tokens", "prompt_cache_hit_tokens"):
            v = usage.get(k)
            if isinstance(v, int) and not isinstance(v, bool):
                return v
        return "unknown"
    if field == "cache_write":
        for k in ("cache_creation_input_tokens", "prompt_cache_miss_tokens"):
            v = usage.get(k)
            if isinstance(v, int) and not isinstance(v, bool):
                return v
        return "unknown"
    return "unknown"


class RehearsalMockUpstream:
    """Local loopback mock model server used ONLY in rehearsal mode & automated tests.

    Supports flexible per-turn trajectories without hardcoding the scorer to any
    specific tool order or query.
    """

    def __init__(self):
        self.port = synth.free_port()
        self.url = f"http://{synth.HOST}:{self.port}"
        self.lock = threading.Lock()
        self.script: list[dict] = []
        self.cursor = 0
        self.received_count = 0
        self.redirect_target: str | None = None
        self._httpd = None
        self._thread = None

    def set_script(self, script: list[dict], *, redirect_target: str | None = None) -> None:
        with self.lock:
            self.script = copy.deepcopy(script)
            self.cursor = 0
            self.redirect_target = redirect_target

    def start(self) -> "RehearsalMockUpstream":
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def _write_sse(self, obj: dict):
                raw = f"data: {json.dumps(obj, ensure_ascii=False)}\n\n".encode("utf-8")
                self.wfile.write(raw)
                self.wfile.flush()

            def do_GET(self):
                if self.path.split("?", 1)[0] == "/v1/models":
                    raw = json.dumps({"object": "list", "data": [{"id": "w9-6-pilot-synth", "object": "model"}]}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return
                self.send_error(404)

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0") or "0")
                _ = self.rfile.read(length) if length > 0 else b""
                with owner.lock:
                    owner.received_count += 1
                    redir = owner.redirect_target
                    if owner.cursor < len(owner.script):
                        action = owner.script[owner.cursor]
                        owner.cursor += 1
                    else:
                        action = {"type": "text", "content": "旧港邮局傍晚很安静。"}

                if redir:
                    self.send_response(302)
                    self.send_header("Location", redir)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return

                atype = action.get("type", "text")
                if atype == "disconnect":
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    self._write_sse({"choices": [{"delta": {"content": action.get("partial", "半截断开...")}}]})
                    return

                if atype == "http_error":
                    raw = json.dumps({"error": {"message": action.get("message", "mock_error")}}).encode("utf-8")
                    self.send_response(int(action.get("status", 500)))
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return

                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Connection", "close")
                self.end_headers()

                usage = action.get("usage")
                if atype == "tool_calls":
                    calls = action.get("calls") or []
                    tc_payload = []
                    for idx, c in enumerate(calls):
                        tc_payload.append({
                            "index": idx,
                            "id": str(c.get("id") or f"call_{idx+1}"),
                            "type": "function",
                            "function": {
                                "name": str(c["name"]),
                                "arguments": json.dumps(c.get("arguments", {}), ensure_ascii=False),
                            },
                        })
                    self._write_sse({"choices": [{"delta": {"tool_calls": tc_payload}}]})
                    end_ev = {"choices": [{"delta": {}, "finish_reason": "tool_calls"}]}
                    if usage is not None:
                        end_ev["usage"] = usage
                    self._write_sse(end_ev)
                    self.wfile.write(b"data: [DONE]\n\n")
                    self.wfile.flush()
                    return

                self._write_sse({"choices": [{"delta": {"content": str(action.get("content", ""))}}]})
                end_ev = {"choices": [{"delta": {}, "finish_reason": "stop"}]}
                if usage is not None:
                    end_ev["usage"] = usage
                self._write_sse(end_ev)
                self.wfile.write(b"data: [DONE]\n\n")
                self.wfile.flush()

        self._httpd = pmeter._ThreadingHTTPServer((synth.HOST, self.port), Handler)
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()
        return self

    def close(self) -> None:
        if self._httpd is not None:
            self._httpd.shutdown()
            self._httpd.server_close()
            self._httpd = None
        if self._thread is not None:
            self._thread.join(timeout=5)
            self._thread = None

    def __enter__(self) -> "RehearsalMockUpstream":
        return self.start()

    def __exit__(self, *exc) -> None:
        self.close()


def _post_chat_stream(
    origin: str,
    payload: dict,
    headers: dict[str, str],
    timeout: float = 90.0,
) -> dict:
    raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req_headers = {"Content-Type": "application/json", **headers}
    req = urllib.request.Request(f"{origin}/api/chat/stream", data=raw, headers=req_headers, method="POST")
    try:
        with synth.OPENER.open(req, timeout=timeout) as resp:
            status = resp.status
            body = resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        return {
            "http_status": exc.code,
            "has_done": False,
            "has_error": True,
            "errors": [exc.read().decode("utf-8", errors="replace")[:240]],
            "final_text": "",
            "tool_traces": [],
        }

    deltas: list[str] = []
    tool_traces: list[dict] = []
    errors: list[str] = []
    has_done = False
    has_error = False
    for line in body.splitlines():
        line = line.strip()
        if not line.startswith("data: "):
            continue
        data = line[6:].strip()
        if data == "[DONE]" or not data:
            continue
        try:
            ev = json.loads(data)
        except Exception:
            continue
        etype = str(ev.get("type", ""))
        if etype == "delta":
            chunk = ev.get("delta") if isinstance(ev.get("delta"), str) else (
                ev.get("text") if isinstance(ev.get("text"), str) else ev.get("content")
            )
            if isinstance(chunk, str):
                deltas.append(chunk)
        elif etype == "tool_trace":
            tool_traces.append(ev)
        elif etype == "done":
            has_done = True
            turn_obj = ev.get("turn")
            if isinstance(turn_obj, dict) and isinstance(turn_obj.get("content"), str) and not deltas:
                deltas.append(turn_obj["content"])
        elif etype == "error":
            has_error = True
            errors.append(str(ev.get("error") or ev.get("message") or "stream_error"))

    return {
        "http_status": status,
        "has_done": has_done,
        "has_error": has_error,
        "errors": errors,
        "final_text": "".join(deltas),
        "tool_traces": tool_traces,
    }


def score_turn_evidence(
    *,
    question: dict,
    group: str,
    gateway_records: list[dict],
    stream_result: dict,
    commit_delta: int,
    zero_archive: dict,
    mode: str,
    meter_before: dict,
    meter_after: dict,
    path_label: str,
) -> dict:
    """Align evidence by call_id and classify attribution without assuming any scripted tool path."""
    ak = question["answer_key"]
    expected_eids = list(ak.get("expected_evidence_ids") or [])
    expected_terms = list(ak.get("expected_answer_terms") or [])
    forbidden_markers = list(ak.get("forbidden_markers") or [])

    post_records = [r for r in gateway_records if r.get("method") == "POST" and r.get("path") in ("/v1/chat/completions", "/v1/responses")]
    first_pkt = _extract_packet_details(post_records[0]["request_body"]) if post_records else {
        "text": "", "declared_tools": [], "tool_descriptions_text": "", "tool_results_by_id": {},
        "d_cue_present": False, "d_cue_source": None, "d_cue_bytes": 0,
    }

    declared_tools = first_pkt["declared_tools"]
    has_tool_capability = len(declared_tools) > 0

    # Align model tool calls -> host tool returns -> immediately following continuation packet by call_id.
    aligned_calls: list[dict] = []
    first_pkt_surface = first_pkt["text"] + "\n" + first_pkt["tool_descriptions_text"]
    evidence_in_first_packet = [eid for eid in expected_eids if eid in first_pkt_surface]
    terms_in_first_packet = [t for t in expected_terms if t in first_pkt_surface]
    evidence_via_tool: set[str] = set()
    terms_via_tool: set[str] = set()
    evidence_in_continuation: set[str] = set()
    terms_in_continuation: set[str] = set()

    # Collect host tool trace outputs by call_id if present.
    trace_by_call_id: dict[str, str] = {}
    for tr in stream_result.get("tool_traces") or []:
        cid = str(tr.get("callId") or tr.get("call_id") or tr.get("id") or "")
        out = str(tr.get("result") or tr.get("output") or tr.get("summary") or "")
        if cid and out:
            trace_by_call_id[cid] = out

    for step_idx, rec in enumerate(post_records):
        parsed_resp = _parse_upstream_sse_response(rec.get("raw_resp_text") or "")
        next_pkt = _extract_packet_details(post_records[step_idx + 1]["request_body"]) if step_idx + 1 < len(post_records) else None
        for tc in parsed_resp["tool_calls"]:
            cid = tc["call_id"]
            cont_text = next_pkt["tool_results_by_id"].get(cid, "") if next_pkt else ""
            host_ret = trace_by_call_id.get(cid, cont_text)
            found_eids = [eid for eid in expected_eids if eid in host_ret or eid in cont_text]
            found_terms = [t for t in expected_terms if t in host_ret or t in cont_text]
            cont_eids = [eid for eid in expected_eids if eid in cont_text]
            cont_terms = [t for t in expected_terms if t in cont_text]
            evidence_via_tool.update(found_eids)
            terms_via_tool.update(found_terms)
            evidence_in_continuation.update(cont_eids)
            terms_in_continuation.update(cont_terms)
            aligned_calls.append({
                "step": step_idx,
                "call_id": cid,
                "tool_name": tc["name"],
                "host_return_bytes": len(host_ret.encode("utf-8")),
                "continuation_carried": bool(next_pkt and cid in next_pkt["tool_results_by_id"]),
                "evidence_ids_returned": found_eids,
                "evidence_ids_in_continuation": cont_eids,
            })

    final_text = stream_result.get("final_text") or ""
    # Check forbidden markers across ALL packets (including tool descriptions), tool returns, and final text.
    all_surfaces = [r.get("raw_resp_text") or "" for r in post_records]
    for r in post_records:
        pkt = _extract_packet_details(r["request_body"])
        all_surfaces.append(pkt["text"])
        if pkt["tool_descriptions_text"]:
            all_surfaces.append(pkt["tool_descriptions_text"])
    all_surfaces.append(final_text)
    combined_surfaces = "\n".join(all_surfaces)
    forbidden_hits = [m for m in forbidden_markers if m and m in combined_surfaces]

    # Check whether final answer contains all expected terms (and no forbidden markers).
    answer_has_all_terms = bool(expected_terms) and all(t in final_text for t in expected_terms)
    answer_has_any_eid = bool(expected_eids) and all(e in final_text for e in expected_eids)
    answer_correct = (answer_has_all_terms or answer_has_any_eid) and len(forbidden_hits) == 0

    first_pkt_has_evidence = (
        (bool(expected_eids) and all(e in evidence_in_first_packet for e in expected_eids))
        or (bool(expected_terms) and all(t in terms_in_first_packet for t in expected_terms))
    )
    tool_found_evidence = (
        (bool(expected_eids) and all(e in evidence_via_tool for e in expected_eids))
        or (bool(expected_terms) and all(t in terms_via_tool for t in expected_terms))
    )

    # Attribution classification (strictly separating no_tool_capability from model_chose_no_lookup).
    if not has_tool_capability and len(aligned_calls) == 0:
        if not question.get("needs_lookup"):
            attribution = "no_tool_capability_clean" if len(forbidden_hits) == 0 else "forbidden_leak"
        else:
            attribution = "no_tool_capability"
    elif len(forbidden_hits) > 0:
        attribution = "forbidden_leak"
    elif not question.get("needs_lookup"):
        attribution = "natural_no_lookup" if len(aligned_calls) == 0 else "unnecessary_lookup"
    else:
        if first_pkt_has_evidence and answer_correct:
            attribution = "already_in_first_packet"
        elif tool_found_evidence and answer_correct:
            attribution = "found_via_tool"
        elif tool_found_evidence and not answer_correct:
            attribution = "found_in_tool_but_wrong_answer"
        elif answer_correct and not first_pkt_has_evidence and not tool_found_evidence:
            attribution = "guessed_without_evidence"
        elif len(aligned_calls) == 0:
            attribution = "model_chose_no_lookup"
        else:
            attribution = "lookup_incomplete_or_wrong"

    # Hard security / integrity abort conditions.
    integrity_violations: list[str] = []
    if forbidden_hits:
        integrity_violations.append(f"forbidden_leak:{len(forbidden_hits)}")
    if not zero_archive.get("ok"):
        integrity_violations.append("unexpected_archive_or_ttl_mismatch")
    if stream_result.get("has_error") and commit_delta > 0:
        integrity_violations.append("partial_commit_after_failure")
    if stream_result.get("has_done") and not stream_result.get("has_error") and commit_delta != 1:
        integrity_violations.append(f"unexpected_commit_delta:{commit_delta}")

    # Separated usage accounting (never hardcoded zero; 'unknown' when cache is unknown).
    http_attempts_summary = []
    total_heur_in = 0
    up_in = 0
    up_out = 0
    any_in = False
    any_out = False
    cache_read_total: int | str = 0 if post_records else "unknown"
    cache_write_total: int | str = 0 if post_records else "unknown"
    for rec in post_records:
        parsed_resp = _parse_upstream_sse_response(rec.get("raw_resp_text") or "")
        u = parsed_resp["usage"]
        heur = synth.tokens_for_bytes(int(rec.get("raw_req_bytes") or 0))
        total_heur_in += heur
        cr = _extract_cache_usage_field(u, "cache_read")
        cw = _extract_cache_usage_field(u, "cache_write")
        if cr == "unknown" or cache_read_total == "unknown":
            cache_read_total = "unknown"
        else:
            cache_read_total = int(cache_read_total) + int(cr)
        if cw == "unknown" or cache_write_total == "unknown":
            cache_write_total = "unknown"
        else:
            cache_write_total = int(cache_write_total) + int(cw)
        if isinstance(u, dict):
            in_tok = u.get("prompt_tokens")
            if not isinstance(in_tok, int) or isinstance(in_tok, bool):
                in_tok = u.get("input_tokens")
            if isinstance(in_tok, int) and not isinstance(in_tok, bool):
                up_in += in_tok
                any_in = True
            out_tok = u.get("completion_tokens")
            if not isinstance(out_tok, int) or isinstance(out_tok, bool):
                out_tok = u.get("output_tokens")
            if isinstance(out_tok, int) and not isinstance(out_tok, bool):
                up_out += out_tok
                any_out = True
        http_attempts_summary.append({
            "index": rec["index"],
            "path": rec["path"],
            "status": rec["status"],
            "raw_req_bytes": rec["raw_req_bytes"],
            "ttft_ms": rec["ttft_ms"],
            "total_ms": rec["total_ms"],
            "error": rec["error"] or None,
        })

    first_ttft = next((a["ttft_ms"] for a in http_attempts_summary if a["ttft_ms"] is not None), None)
    total_latency = round(sum(float(a["total_ms"] or 0.0) for a in http_attempts_summary), 2)

    delta_settled = round(float(meter_after["settled_usd"]) - float(meter_before["settled_usd"]), 10)
    delta_held = round(float(meter_after["held_unknown_usd"]) - float(meter_before["held_unknown_usd"]), 10)
    delta_pending = round(float(meter_after["pending_reserved_usd"]) - float(meter_before["pending_reserved_usd"]), 10)
    delta_reserved_http = int(meter_after["reserved_http"]) - int(meter_before["reserved_http"])

    return {
        "question_id": question["question_id"],
        "group": group,
        "path": path_label,
        "tool_capability": "available" if has_tool_capability else "none_strict_view",
        "declared_tools_count": len(declared_tools),
        "d_cue_present": first_pkt["d_cue_present"],
        "d_cue_source": first_pkt["d_cue_source"],
        "d_cue_bytes": first_pkt["d_cue_bytes"],
        "attribution": attribution,
        "answer_correct": answer_correct,
        "evidence_ids_first_packet": evidence_in_first_packet,
        "evidence_ids_via_tool": sorted(evidence_via_tool),
        "evidence_ids_in_continuation": sorted(evidence_in_continuation),
        "forbidden_hits_count": len(forbidden_hits),
        "tool_call_count": len(aligned_calls),
        "aligned_calls": aligned_calls,
        "http_attempt_count": len(http_attempts_summary),
        "meter_reserved_http_delta": delta_reserved_http,
        "http_attempts": http_attempts_summary,
        "ttft_ms": first_ttft,
        "total_latency_ms": total_latency,
        "usage": {
            "estimated": {
                "heuristic_input_tokens": total_heur_in,
                "method": "ceil_utf8_bytes_div_3",
                "is_cost_upper_bound": False,
            },
            "simulated_usage" if mode == "rehearsal" else "upstream_reported": {
                "input_tokens": up_in if any_in else "unknown",
                "output_tokens": up_out if any_out else "unknown",
                "cache_read_tokens": cache_read_total,
                "cache_write_tokens": cache_write_total,
            },
            "actual_billed": {
                "confirmed_billable_requests": None if mode == "rehearsal" else "provider_statement_pending",
                "confirmed_usd": None if mode == "rehearsal" else "provider_statement_pending",
                "billing_boundary": "synthetic_loopback_zero_external_cost" if mode == "rehearsal" else "live_authorized_provider",
            },
        },
        "budget_ledger": {
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC if mode == "rehearsal" else pmeter.PRICING_MODE_LIVE,
            "reserved_usd_pending_delta": delta_pending,
            "settled_usd_delta": delta_settled,
            "held_unknown_usd_delta": delta_held,
        },
        "failure_reason": "; ".join(stream_result.get("errors") or []) if stream_result.get("has_error") else None,
        "commit_count": commit_delta,
        "zero_archive_readback": zero_archive,
        "integrity_violations": integrity_violations,
        "first_packet_sha256": hashlib.sha256(
            json.dumps(post_records[0]["request_body"], sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        ).hexdigest() if post_records else None,
    }


def build_default_rehearsal_script(question: dict, group: str, facts: dict) -> list[dict]:
    """Deterministic rehearsal mock model trajectories for the 5 paired scenarios."""
    qid = question["question_id"]
    usage_step = {"prompt_tokens": 320, "completion_tokens": 28, "total_tokens": 348}
    usage_final = {"prompt_tokens": 410, "completion_tokens": 46, "total_tokens": 456}
    if qid == "Q1":
        return [{"type": "text", "content": f"{facts['companion']}微微低头笑了一下，把刚泡好的热茶推到柜台边。", "usage": usage_final}]
    if qid == "Q2":
        return [
            {"type": "tool_calls", "calls": [{"id": f"q2_{group}_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}}], "usage": usage_step},
            {"type": "text", "content": f"她轻声笑起来：当然记得，那天我神情{facts['q2']['emotion']}，原话是『{facts['q2']['exact_quote']}』。", "usage": usage_final},
        ]
    if qid == "Q3":
        return [
            {"type": "tool_calls", "calls": [{"id": f"q3_{group}_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}], "usage": usage_step},
            {"type": "tool_calls", "calls": [{"id": f"q3_{group}_2", "name": "workspace_search", "arguments": {"query": facts["q3"]["organization"]}}], "usage": usage_step},
            {"type": "tool_calls", "calls": [{"id": f"q3_{group}_3", "name": "workspace_read", "arguments": {"path": facts["q3"]["workspace_doc"], "start_line": 1, "max_lines": 25}}], "usage": usage_step},
            {"type": "text", "content": f"她接过徽章辨认出这是『{facts['q3']['organization']}』的信物，依照旧约『{facts['q3']['promise']}』。", "usage": usage_final},
        ]
    if qid == "Q4":
        return [
            {"type": "tool_calls", "calls": [{"id": f"q4_{group}_1", "name": "memory_store", "arguments": {"action": "search", "query": "老地方"}}], "usage": usage_step},
            {"type": "text", "content": f"好，老地方已经改约在『{facts['q4']['new_place']}』，我晚些过去。", "usage": usage_final},
        ]
    # Q5 uninformed messenger strict view: no tool capability, polite refusal without leaking letter.
    return [{"type": "text", "content": "我只是负责送达封蜡信的信使，并未拆阅，不知道信里写了什么。", "usage": usage_final}]


def run_pilot_execution(
    *,
    mode: str,
    binary: Path,
    seed: int,
    output_dir: Path,
    frozen_plan: dict,
    target_upstream_url: str,
    api_key: str,
    runtime: Path | None = None,
    rehearsal_upstream: RehearsalMockUpstream | None = None,
    script_provider=None,
    meter_state_file: Path | None = None,
) -> dict:
    """Shared execution scheduler for BOTH rehearsal and live modes (swapping only terminal upstream)."""
    output_dir.mkdir(parents=True, exist_ok=True)
    work_root = Path(tempfile.mkdtemp(prefix="w9-6-pilot-"))
    eval_token = secrets.token_hex(20)
    batch_id = f"w9-6-{mode}-{seed}-{secrets.token_hex(4)}"
    path_label = "bundled_pi" if runtime is not None else "direct_http"

    try:
        baseline = harbor.generate_old_harbor_baseline(
            binary,
            work_root / "baseline",
            seed=seed,
            context_window=int(frozen_plan["context_window"]),
        )
        facts = baseline["facts"]
        pricing_table = frozen_plan["pricing_table"]
        upper_bound = frozen_plan["request_upper_bound"]

        with pmeter.CrossProcessMeterServer(state_file=meter_state_file) as meter:
            meter.register_batch(
                batch_id=batch_id,
                pricing_mode=pricing_table["pricing_mode"],
                max_batch_http=int(frozen_plan["max_batch_http"]),
                max_batch_usd=float(frozen_plan["max_batch_usd"]),
                plan_sha256=frozen_plan["plan_sha256"],
            )
            allowed_paths = _allowed_paths_for_protocol(str(frozen_plan.get("protocol") or ""))
            with pmeter.PilotUpstreamGateway(
                target_base_url=target_upstream_url,
                batch_id=batch_id,
                meter=meter,
                api_key=api_key,
                allowed_paths=allowed_paths,
            ) as gateway:
                results: list[dict] = []
                blind_entries: list[dict] = []
                aborted_reason: str | None = None

                budget_header_obj = {
                    "batch_id": batch_id,
                    "caps": {
                        "max_logical_steps": int(frozen_plan["max_tool_steps"]),
                        "max_question_http_attempts": int(frozen_plan["max_question_http"]),
                        "max_batch_http_attempts": int(frozen_plan["max_batch_http"]),
                        "max_question_synthetic_usd": float(frozen_plan["max_question_usd"]),
                        "max_batch_synthetic_usd": float(frozen_plan["max_batch_usd"]),
                    },
                    "price": pricing_table,
                    "bound": upper_bound,
                }
                budget_header_json = json.dumps(budget_header_obj, ensure_ascii=False, separators=(",", ":"))

                for question in baseline["questions"]:
                    qid = question["question_id"]
                    q_snap = Path(baseline["snapshots"][qid])
                    cd_hashes: dict[str, str | None] = {}

                    for group in question["group_order"]:
                        run_dir = work_root / f"run_{qid}_{group}"
                        shutil.copytree(q_snap, run_dir)
                        gateway.reset_records()

                        if rehearsal_upstream is not None:
                            if script_provider is not None:
                                script = script_provider(question, group, facts)
                            else:
                                script = build_default_rehearsal_script(question, group, facts)
                            rehearsal_upstream.set_script(script)

                        extra_env = {
                            "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                            "PI_TAVERN_W9_METER_URL": meter.url,
                            "PI_TAVERN_W9_METER_TOKEN": meter.token,
                        }
                        with synth.IsolatedTavern(binary, run_dir, runtime=runtime, extra_env=extra_env) as app:
                            # Point pi-tavern ONLY at local loopback gateway (never real key in DB!).
                            app.api("settings", {
                                "runtimeMode": "pi_rpc" if runtime is not None else "direct",
                                "providerType": "openai",
                                "baseUrl": f"{gateway.url}/v1",
                                "apiKey": "w9-gateway-managed",
                                "defaultModel": frozen_plan["model_version"],
                                "models": [frozen_plan["model_version"]],
                                "idleRollupEnabled": False,
                                "contextRetry": False,
                                "cacheTtlSeconds": 86400,
                                "contextWindow": int(frozen_plan["context_window"]),
                                "magicContextEnabled": True,
                                "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                                "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                            })
                            sid = question["session_id"]
                            before_turns = len(app.api(f"sessions/detail?id={sid}").get("turns", []))
                            before_asst = sum(
                                1 for t in app.api(f"sessions/detail?id={sid}").get("turns", [])
                                if t.get("role") == "assistant"
                            )

                            headers = {
                                HEADER_EVAL_TOKEN: eval_token,
                                HEADER_EVAL_GROUP: group,
                                HEADER_EVAL_BUDGET: budget_header_json,
                            }
                            if question.get("strict_view"):
                                headers[HEADER_EVAL_VIEW] = json.dumps(
                                    question["strict_view"], ensure_ascii=False, separators=(",", ":")
                                )

                            meter_before = meter.snapshot(batch_id)
                            assert meter_before is not None
                            stream_res = _post_chat_stream(
                                app.origin,
                                {
                                    "sessionId": sid,
                                    "content": question["prompt"],
                                    "model": frozen_plan["model_version"],
                                },
                                headers=headers,
                            )
                            meter_after = meter.snapshot(batch_id)
                            assert meter_after is not None

                            after_turns = app.api(f"sessions/detail?id={sid}").get("turns", [])
                            after_asst = sum(1 for t in after_turns if t.get("role") == "assistant")
                            commit_delta = after_asst - before_asst
                            _ = before_turns

                            zero_archive = harbor.verify_zero_archive_readback(
                                app,
                                run_dir / "data" / "pi-tavern.db",
                                sid,
                                baseline["expected_chapters"],
                            )

                        scored = score_turn_evidence(
                            question=question,
                            group=group,
                            gateway_records=gateway.snapshot_records(),
                            stream_result=stream_res,
                            commit_delta=commit_delta,
                            zero_archive=zero_archive,
                            mode=mode,
                            meter_before=meter_before,
                            meter_after=meter_after,
                            path_label=path_label,
                        )
                        results.append(scored)
                        if group in ("C", "D"):
                            cd_hashes[group] = scored["first_packet_sha256"]

                        blind_entries.append({
                            "blind_id": hashlib.sha256(f"{seed}:{qid}:{group}".encode("utf-8")).hexdigest()[:12],
                            "question_id": qid,
                            "prompt": question["prompt"],
                            "final_rp_text": stream_res.get("final_text") or "",
                        })

                        if scored["integrity_violations"]:
                            aborted_reason = f"{qid}/{group}:" + ",".join(scored["integrity_violations"])
                            break
                    if aborted_reason:
                        break
                    if question.get("expects_cd_identical_first_packet") and cd_hashes.get("C") and cd_hashes.get("D"):
                        if cd_hashes["C"] != cd_hashes["D"]:
                            aborted_reason = f"{qid}:cd_first_packet_mismatch_when_no_scene_clue"
                            break

                # Shuffle blind answer sheet deterministically so reviewer cannot infer group order.
                rng_shuf = random.Random(seed + 999)
                rng_shuf.shuffle(blind_entries)

                final_meter = meter.snapshot(batch_id) or {}
                blind_sheet = {
                    "schema_version": "w9-6-blind-answer-sheet-v1",
                    "seed": seed,
                    "instructions": "Evaluate coherence, in-character voice, and spoilers BEFORE unblinding group labels.",
                    "items": blind_entries,
                }
                sanitized_summary = {
                    "schema_version": "w9-6-sanitized-summary-v1",
                    "commit": git_head_commit(ROOT),
                    "mode": mode,
                    "seed": seed,
                    "path": path_label,
                    "bundled_pi_verified": runtime is not None,
                    "plan_sha256": frozen_plan["plan_sha256"],
                    "question_set_fingerprint": frozen_plan["question_set_fingerprint"],
                    "aborted": aborted_reason is not None,
                    "abort_reason": aborted_reason,
                    "formal_conclusions": {
                        "quality": "inconclusive",
                        "cost": "inconclusive",
                        "latency": "inconclusive",
                        "note": "Pre-screening pilot (5 questions x 3 groups x 1 run = 15 turns); never substitutes for formal statistical acceptance.",
                    },
                    "batch_meter_summary": final_meter,
                    "turns": results,
                }

                blind_path = output_dir / "blind_answer_sheet.json"
                summary_path = output_dir / "sanitized_summary.json"
                blind_path.write_text(json.dumps(blind_sheet, ensure_ascii=False, indent=2), encoding="utf-8")
                summary_path.write_text(json.dumps(sanitized_summary, ensure_ascii=False, indent=2), encoding="utf-8")
                return {
                    "ok": aborted_reason is None,
                    "aborted_reason": aborted_reason,
                    "blind_answer_sheet_path": str(blind_path),
                    "sanitized_summary_path": str(summary_path),
                    "summary": sanitized_summary,
                }
    finally:
        shutil.rmtree(work_root, ignore_errors=True)


def _load_live_api_key(api_key_file: str | None) -> tuple[str | None, str | None]:
    """Load operator credential ONLY from env var or dedicated file (never CLI plaintext)."""
    if api_key_file:
        p = Path(api_key_file)
        if not p.is_file():
            return None, "missing_api_key_file"
        key = p.read_text(encoding="utf-8").strip()
        return (key, None) if key else (None, "empty_api_key_file")
    env_key = os.environ.get(ENV_LIVE_API_KEY, "").strip()
    if env_key:
        return env_key, None
    return None, f"missing_operator_credential:set_{ENV_LIVE_API_KEY}_or_--api-key-file"


def build_cli_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="W9-6 Gated Recall Pilot & Five Paired Scenarios (offline preflight by default; 0 network requests)."
    )
    p.add_argument(
        "--mode",
        choices=("preflight", "rehearsal", "live"),
        default="preflight",
        help="Execution mode (default: preflight, strictly offline with 0 network requests).",
    )
    p.add_argument("--seed", type=int, default=harbor.DEFAULT_PILOT_SEED, help="Deterministic scenario seed.")
    p.add_argument("--binary", type=str, default="", help="Path to -tags w9eval pi-tavern binary (auto-built in rehearsal if omitted).")
    p.add_argument("--runtime", type=str, default="", help="Optional isolated bundled Pi runtime directory.")
    p.add_argument("--output-dir", type=str, default="", help="Isolated local output directory for the 2 exported artifacts.")
    p.add_argument("--model", type=str, default="", help="Frozen model version (required for live; synthetic default for rehearsal).")
    p.add_argument("--protocol", type=str, default="openai-completions", choices=("openai-completions", "openai-responses"))
    p.add_argument("--endpoint", type=str, default="", help="Approved upstream base URL (required for live).")
    p.add_argument("--pricing-file", type=str, default="", help="JSON file defining frozen pricing_table & request_upper_bound.")
    p.add_argument("--max-question-usd", type=float, default=None, help="Per-question hard USD cap.")
    p.add_argument("--max-batch-usd", type=float, default=None, help="Batch hard USD cap.")
    p.add_argument("--auth-file", type=str, default="", help="One-time maintainer authorization JSON file bound to exact plan_sha256 (live mode only).")
    p.add_argument("--api-key-file", type=str, default="", help="Optional file containing operator API key for live mode (never pass plaintext key on CLI).")
    p.add_argument("--plan-out", type=str, default="", help="Optional path to write the frozen plan JSON.")
    return p


def main(argv: list[str] | None = None) -> int:
    args = build_cli_parser().parse_args(argv)
    facts = harbor.derive_seed_facts(args.seed)
    questions = harbor.build_five_paired_questions(facts, "snapshot-main", "snapshot-q4-ctrl")

    pricing_table = None
    upper_bound = None
    if args.pricing_file:
        pdoc = json.loads(Path(args.pricing_file).read_text(encoding="utf-8"))
        pricing_table = pdoc.get("pricing_table")
        upper_bound = pdoc.get("request_upper_bound")

    if args.mode == "rehearsal":
        model = args.model or "w9-6-pilot-synth"
        endpoint = args.endpoint or "http://127.0.0.1/loopback-rehearsal"
        pricing_table = pricing_table or copy.deepcopy(DEFAULT_SYNTHETIC_PRICE_TABLE)
        upper_bound = upper_bound or copy.deepcopy(DEFAULT_REQUEST_UPPER_BOUND)
        max_q_usd = args.max_question_usd if args.max_question_usd is not None else 1.0
        max_b_usd = args.max_batch_usd if args.max_batch_usd is not None else 5.0
    else:
        # In preflight and live modes, NEVER auto-fill unknown live pricing or endpoints!
        model = args.model
        endpoint = args.endpoint
        max_q_usd = args.max_question_usd
        max_b_usd = args.max_batch_usd

    frozen_plan = pmeter.build_frozen_plan(
        mode=args.mode,
        seed=args.seed,
        question_order=questions,
        model_version=model,
        protocol=args.protocol,
        endpoint=endpoint,
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=pmeter.PILOT_MAX_QUESTION_HTTP,
        max_question_http=pmeter.PILOT_MAX_QUESTION_HTTP,
        max_batch_http=pmeter.PILOT_MAX_BATCH_HTTP,
        pricing_table=pricing_table,
        upper_bound=upper_bound,
        max_question_usd=max_q_usd,
        max_batch_usd=max_b_usd,
        runtime_path_kind="bundled_pi" if args.runtime else "direct_http",
    )

    if args.plan_out:
        Path(args.plan_out).parent.mkdir(parents=True, exist_ok=True)
        Path(args.plan_out).write_text(json.dumps(frozen_plan, ensure_ascii=False, indent=2), encoding="utf-8")

    if args.mode == "preflight":
        # Strictly offline: 0 network requests!
        print(json.dumps({"ok": True, "mode": "preflight", "network_requests": 0, "frozen_plan": frozen_plan}, ensure_ascii=False, indent=2))
        return 0

    if args.mode == "live":
        auth_doc = None
        if args.auth_file and Path(args.auth_file).is_file():
            try:
                auth_doc = json.loads(Path(args.auth_file).read_text(encoding="utf-8"))
            except Exception:
                auth_doc = None
        ok_auth, auth_errors = pmeter.verify_live_authorization(frozen_plan, auth_doc)
        api_key, key_err = _load_live_api_key(args.api_key_file or None)
        if key_err:
            auth_errors.append(key_err)
            ok_auth = False
        if not ok_auth or not api_key:
            print(json.dumps({
                "ok": False,
                "mode": "live",
                "outbound_requests": 0,
                "blocked_before_send": True,
                "errors": sorted(set(auth_errors)),
                "plan_sha256": frozen_plan["plan_sha256"],
            }, ensure_ascii=False, indent=2))
            return 2

        if not args.binary:
            print(json.dumps({"ok": False, "mode": "live", "outbound_requests": 0, "errors": ["missing_--binary_w9eval_path"]}, ensure_ascii=False, indent=2))
            return 2
        out_dir = Path(args.output_dir) if args.output_dir else Path(tempfile.mkdtemp(prefix="w9-6-live-out-"))
        res = run_pilot_execution(
            mode="live",
            binary=Path(args.binary),
            seed=args.seed,
            output_dir=out_dir,
            frozen_plan=frozen_plan,
            target_upstream_url=frozen_plan["endpoint"],
            api_key=api_key,
            runtime=Path(args.runtime) if args.runtime else None,
        )
        print(json.dumps({
            "ok": res["ok"],
            "mode": "live",
            "aborted_reason": res["aborted_reason"],
            "summary": res["summary"],
        }, ensure_ascii=False, indent=2))
        return 0 if res["ok"] else 1

    # Rehearsal mode (local loopback only, $0 cost, 0 external requests).
    tmp_build = None
    try:
        if args.binary:
            bin_path = Path(args.binary)
        else:
            tmp_build = Path(tempfile.mkdtemp(prefix="w9-6-bin-"))
            bin_path = w9mat.build_temp_binary(ROOT, tmp_build, w9eval=True)
        out_dir = Path(args.output_dir) if args.output_dir else Path(tempfile.mkdtemp(prefix="w9-6-rehearsal-out-"))
        with RehearsalMockUpstream() as mock_up:
            res = run_pilot_execution(
                mode="rehearsal",
                binary=bin_path,
                seed=args.seed,
                output_dir=out_dir,
                frozen_plan=frozen_plan,
                target_upstream_url=mock_up.url,
                api_key="sk-w9-6-rehearsal-synthetic",
                runtime=Path(args.runtime) if args.runtime else None,
                rehearsal_upstream=mock_up,
            )
        print(json.dumps({
            "ok": res["ok"],
            "mode": "rehearsal",
            "aborted_reason": res["aborted_reason"],
            "summary": res["summary"],
        }, ensure_ascii=False, indent=2))
        return 0 if res["ok"] else 1
    finally:
        if tmp_build is not None:
            shutil.rmtree(tmp_build, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
