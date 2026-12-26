#!/usr/bin/env python3
"""W9-1 isolated loopback recall evaluation, negative-control & counterexample runner.

Exercises the official POST /api/chat/stream endpoint against a loopback mock
upstream over strictly isolated temporary --data-dir clones (0 external model
requests, 0 cost budget).

NOTE ON SCOPE:
Scripted tool calls from the loopback mock upstream verify transport, context
assembly, five-stage evidence propagation, permission filtering, commit
integrity, and counting mechanics ONLY. They do NOT measure autonomous model
recall rate.
"""
from __future__ import annotations

import argparse
from contextlib import contextmanager
import copy
import http.server
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
FIXTURES_DIR = HERE / "fixtures"
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import w9_recall_synth as synth  # noqa: E402

HOST = synth.HOST
OPENER = synth.OPENER


def flatten_text(value) -> str:
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return "\n".join(flatten_text(item) for item in value)
    if isinstance(value, dict):
        parts = []
        for key in ("text", "content", "value", "output", "arguments"):
            if key in value and value[key] is not None:
                parts.append(flatten_text(value[key]))
        return "\n".join(p for p in parts if p)
    return ""


def extract_request_views(path: str, body: dict) -> dict:
    """Extract flattened text, tool messages, and declared tool names from an upstream payload."""
    parts: list[str] = []
    tool_messages: list[dict] = []
    declared_tools: list[str] = []

    if isinstance(body.get("instructions"), str):
        parts.append(body["instructions"])

    messages = body.get("messages")
    if isinstance(messages, list):
        for msg in messages:
            if not isinstance(msg, dict):
                continue
            role = str(msg.get("role", ""))
            content_txt = flatten_text(msg.get("content"))
            if content_txt:
                parts.append(content_txt)
            if role in ("tool", "toolResult"):
                tool_messages.append({
                    "role": role,
                    "tool_call_id": str(msg.get("tool_call_id") or msg.get("call_id") or ""),
                    "content": content_txt,
                })
            for tc in msg.get("tool_calls") or []:
                if isinstance(tc, dict):
                    fn = tc.get("function") or {}
                    parts.append(str(fn.get("name", "")))
                    parts.append(str(fn.get("arguments", "")))

    inp = body.get("input")
    if isinstance(inp, list):
        for item in inp:
            if not isinstance(item, dict):
                continue
            itype = str(item.get("type", ""))
            role = str(item.get("role", ""))
            if itype == "function_call_output":
                out_txt = flatten_text(item.get("output"))
                parts.append(out_txt)
                tool_messages.append({
                    "role": "function_call_output",
                    "tool_call_id": str(item.get("call_id", "")),
                    "content": out_txt,
                })
            elif itype == "function_call":
                parts.append(str(item.get("name", "")))
                parts.append(str(item.get("arguments", "")))
            else:
                txt = flatten_text(item.get("content"))
                if txt:
                    parts.append(txt)
                if role == "tool":
                    tool_messages.append({
                        "role": role,
                        "tool_call_id": str(item.get("tool_call_id", "")),
                        "content": txt,
                    })

    for td in body.get("tools") or []:
        if not isinstance(td, dict):
            continue
        if isinstance(td.get("function"), dict) and td["function"].get("name"):
            declared_tools.append(str(td["function"]["name"]))
        elif td.get("name"):
            declared_tools.append(str(td["name"]))

    return {
        "text": "\n".join(parts),
        "tool_messages": tool_messages,
        "declared_tools": declared_tools,
    }


def extract_agent_tools_guide_titles(first_packet_text: str, known_titles: list[str]) -> list[str]:
    """Check which deferred titles appear inside <agent_tools_guide> in Stage 1."""
    m = re.search(r"<agent_tools_guide>(.*?)</agent_tools_guide>", first_packet_text, re.DOTALL)
    guide = m.group(1) if m else first_packet_text
    return [title for title in known_titles if title in guide]


class PreSendBudgetExceeded(Exception):
    """Raised BEFORE any HTTP packet leaves the client when test budget is exhausted."""


class PreSendBudgetGuard:
    """Reserve-before-send HTTP attempt guard (stops before sending next packet)."""

    def __init__(self, max_http_attempts: int):
        self.max_http_attempts = max_http_attempts
        self.reserved = 0
        self.intercepted_before_send = 0

    def reserve(self, needed: int = 1) -> None:
        if self.reserved + needed > self.max_http_attempts:
            self.intercepted_before_send += 1
            raise PreSendBudgetExceeded(
                f"budget_exhausted_before_send:reserved={self.reserved},needed={needed},cap={self.max_http_attempts}"
            )
        self.reserved += needed


class W9MockHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def handle_one_request(self):
        try:
            super().handle_one_request()
        except ConnectionResetError:
            if getattr(self, "raw_requestline", b""):
                raise

    def log_message(self, *args):
        pass

    def _send_json(self, status: int, payload: dict):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        path = self.path.split("?", 1)[0]
        if path != "/v1/models":
            self.send_error(404)
            return
        self._send_json(200, {"object": "list", "data": [{"id": "w9-synth", "object": "model"}]})

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        if path not in ("/v1/chat/completions", "/v1/responses"):
            self.send_error(404)
            return

        length = int(self.headers.get("Content-Length", "0") or "0")
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception:
            body = {}

        views = extract_request_views(path, body)
        combined = views["text"]
        is_rollup = any(tok in combined for tok in (
            "专业的小说与角色扮演剧情归档编辑",
            "原始对话片段",
            "请归档以下第 #",
        ))

        if is_rollup:
            m = re.search(r"第 #(\d+) ~ #(\d+) 楼", combined)
            s_floor, e_floor = (int(m.group(1)), int(m.group(2))) if m else (0, 0)
            content = (
                f"<chapter_card><title>W9ROLLUP_{s_floor}_{e_floor}</title>"
                f"<summary>W9 合成同步归档摘要 {s_floor}-{e_floor}</summary>"
                f"<state>正常</state><hooks></hooks><memories></memories></chapter_card>"
            )
            with self.server.lock:
                self.server.records.append({
                    "index": len(self.server.records),
                    "path": path,
                    "status": 200,
                    "is_rollup": True,
                    "raw_bytes": len(raw),
                    "text": combined,
                    "tool_messages": views["tool_messages"],
                    "declared_tools": views["declared_tools"],
                    "emitted_tool_calls": [],
                    "timestamp_ms": int(time.time() * 1000),
                })
            self._send_chat_sse(content, usage={"prompt_tokens": 50, "completion_tokens": 20, "total_tokens": 70})
            return

        with self.server.lock:
            reject_chat = self.server.reject_chat_require_responses
            if path == "/v1/chat/completions" and reject_chat:
                self.server.records.append({
                    "index": len(self.server.records),
                    "path": path,
                    "status": 400,
                    "is_rollup": False,
                    "raw_bytes": len(raw),
                    "text": combined,
                    "tool_messages": views["tool_messages"],
                    "declared_tools": views["declared_tools"],
                    "emitted_tool_calls": [],
                    "timestamp_ms": int(time.time() * 1000),
                })
                do_reject = True
                action = None
            else:
                do_reject = False
                idx = self.server.step_cursor
                if idx < len(self.server.script):
                    action = self.server.script[idx]
                    self.server.step_cursor += 1
                else:
                    action = {"type": "text", "content": "W9 合成默认回复。"}
                emitted = []
                if action.get("type") == "tool_calls":
                    emitted = [
                        {
                            "id": str(c.get("id", f"call_{i+1}")),
                            "name": str(c.get("name", "")),
                            "arguments": c.get("arguments", {}),
                        }
                        for i, c in enumerate(action.get("calls") or [])
                    ]
                status = int(action.get("status", 200)) if action.get("type") == "http_error" else 200
                self.server.records.append({
                    "index": len(self.server.records),
                    "path": path,
                    "status": status,
                    "is_rollup": False,
                    "raw_bytes": len(raw),
                    "text": combined,
                    "tool_messages": views["tool_messages"],
                    "declared_tools": views["declared_tools"],
                    "emitted_tool_calls": emitted,
                    "timestamp_ms": int(time.time() * 1000),
                })

        if do_reject:
            self._send_json(400, {
                "error": {
                    "message": "This model requires /v1/responses endpoint instead of chat completions",
                    "type": "invalid_request_error",
                    "code": "responses_required",
                }
            })
            return

        atype = action.get("type", "text")
        if atype == "http_error":
            self._send_json(int(action.get("status", 400)), {
                "error": {
                    "message": str(action.get("message", "synthetic_upstream_error")),
                    "type": "invalid_request_error",
                }
            })
            return

        if path == "/v1/responses":
            self._send_responses_sse(action)
        else:
            if atype == "tool_calls":
                self._send_chat_tool_sse(action.get("calls") or [])
            elif atype == "stream_error":
                self._send_chat_stream_error(
                    str(action.get("partial_delta", "半截剧情...")),
                    str(action.get("error", "synthetic_stream_abort")),
                )
            else:
                self._send_chat_sse(
                    str(action.get("content", "W9 合成回复。")),
                    usage=action.get("usage") or {"prompt_tokens": 120, "completion_tokens": 24, "total_tokens": 144},
                )

    def _write_sse(self, payload: dict):
        line = f"data: {json.dumps(payload, ensure_ascii=False)}\n\n".encode("utf-8")
        self.wfile.write(line)
        self.wfile.flush()

    def _send_chat_sse(self, content: str, usage: dict):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        self._write_sse({
            "id": "chatcmpl-w9",
            "object": "chat.completion.chunk",
            "created": 0,
            "model": "w9-synth",
            "choices": [{"index": 0, "delta": {"role": "assistant", "content": content}, "finish_reason": None}],
        })
        self._write_sse({
            "id": "chatcmpl-w9",
            "object": "chat.completion.chunk",
            "created": 0,
            "model": "w9-synth",
            "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
            "usage": usage,
        })
        self.wfile.write(b"data: [DONE]\n\n")

    def _send_chat_tool_sse(self, calls: list[dict]):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        tc_deltas = []
        for idx, c in enumerate(calls):
            args = c.get("arguments", {})
            args_str = args if isinstance(args, str) else json.dumps(args, ensure_ascii=False)
            tc_deltas.append({
                "index": idx,
                "id": str(c.get("id", f"call_w9_{idx+1}")),
                "type": "function",
                "function": {"name": str(c.get("name", "")), "arguments": args_str},
            })
        self._write_sse({
            "id": "chatcmpl-w9-tc",
            "object": "chat.completion.chunk",
            "created": 0,
            "model": "w9-synth",
            "choices": [{"index": 0, "delta": {"role": "assistant", "tool_calls": tc_deltas}, "finish_reason": None}],
        })
        self._write_sse({
            "id": "chatcmpl-w9-tc",
            "object": "chat.completion.chunk",
            "created": 0,
            "model": "w9-synth",
            "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}],
            "usage": {"prompt_tokens": 110, "completion_tokens": 18, "total_tokens": 128},
        })
        self.wfile.write(b"data: [DONE]\n\n")

    def _send_chat_stream_error(self, partial_delta: str, err_msg: str):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        self._write_sse({
            "id": "chatcmpl-w9-err",
            "object": "chat.completion.chunk",
            "created": 0,
            "model": "w9-synth",
            "choices": [{"index": 0, "delta": {"role": "assistant", "content": partial_delta}, "finish_reason": None}],
        })
        self._write_sse({"error": {"message": err_msg, "type": "server_error"}})
        self.wfile.write(b"data: [DONE]\n\n")

    def _send_responses_sse(self, action: dict):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        atype = action.get("type", "text")
        if atype == "tool_calls":
            for idx, c in enumerate(action.get("calls") or []):
                args = c.get("arguments", {})
                args_str = args if isinstance(args, str) else json.dumps(args, ensure_ascii=False)
                self._write_sse({
                    "type": "response.output_item.done",
                    "item": {
                        "type": "function_call",
                        "call_id": str(c.get("id", f"resp_call_{idx+1}")),
                        "name": str(c.get("name", "")),
                        "arguments": args_str,
                    },
                })
            self._write_sse({
                "type": "response.completed",
                "response": {
                    "status": "completed",
                    "usage": {"input_tokens": 115, "output_tokens": 16, "input_tokens_details": {"cached_tokens": 0}},
                },
            })
        else:
            content = str(action.get("content", "W9 Responses 合成回复。"))
            self._write_sse({"type": "response.output_text.delta", "delta": content})
            self._write_sse({
                "type": "response.completed",
                "response": {
                    "status": "completed",
                    "usage": {"input_tokens": 130, "output_tokens": 25, "input_tokens_details": {"cached_tokens": 0}},
                },
            })


class W9MockUpstream(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), W9MockHandler)
        self.lock = threading.Lock()
        self.records: list[dict] = []
        self.script: list[dict] = []
        self.step_cursor = 0
        self.reject_chat_require_responses = False

    def endpoint(self) -> str:
        return f"http://{HOST}:{self.server_port}"

    def reset(self, script: list[dict] | None = None, reject_chat_require_responses: bool = False):
        with self.lock:
            self.records.clear()
            self.script = list(script or [])
            self.step_cursor = 0
            self.reject_chat_require_responses = reject_chat_require_responses

    def snapshot(self) -> list[dict]:
        with self.lock:
            return copy.deepcopy(self.records)


@contextmanager
def mock_upstream():
    srv = W9MockUpstream()
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    try:
        yield srv
    finally:
        srv.shutdown()
        srv.server_close()


def post_chat_stream(app: synth.IsolatedTavern, payload: dict, timeout: float = 120.0) -> dict:
    """Call POST /api/chat/stream and capture SSE events, TTFT, and total duration."""
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        f"{app.origin}/api/chat/stream",
        data=data,
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    t0 = time.monotonic()
    first_chunk_ms: float | None = None
    events: list[dict] = []
    deltas: list[str] = []
    errors: list[str] = []
    saw_done_sentinel = False
    status = 0

    try:
        with OPENER.open(req, timeout=timeout) as resp:
            status = resp.status
            for raw_line in resp:
                line = raw_line.strip()
                if not line.startswith(b"data: "):
                    continue
                item = line[6:].strip()
                if item == b"[DONE]":
                    saw_done_sentinel = True
                    continue
                try:
                    ev = json.loads(item.decode("utf-8"))
                except Exception:
                    continue
                events.append(ev)
                if ev.get("type") == "delta" and ev.get("delta"):
                    if first_chunk_ms is None:
                        first_chunk_ms = round((time.monotonic() - t0) * 1000.0, 2)
                    deltas.append(str(ev["delta"]))
                elif ev.get("type") == "error":
                    errors.append(str(ev.get("error", "")))
    except urllib.error.HTTPError as exc:
        status = exc.code
        raw = exc.read().decode("utf-8", "replace")
        try:
            err_body = json.loads(raw)
            errors.append(str(err_body.get("error", raw)))
        except Exception:
            errors.append(raw)

    total_ms = round((time.monotonic() - t0) * 1000.0, 2)
    terminal = events[-1].get("type") if events else ("http_error" if status >= 400 else "none")
    return {
        "http_status": status,
        "terminal": terminal,
        "saw_done_sentinel": saw_done_sentinel,
        "events": events,
        "final_text": "".join(deltas),
        "errors": errors,
        "first_chunk_ms": first_chunk_ms,
        "total_duration_ms": total_ms,
    }


def score_case(
    *,
    case_id: str,
    category: str,
    path: str,
    records: list[dict],
    stream_res: dict,
    db_commit_ok: bool,
    chapters_unchanged: bool,
    rollup_usage_count: int,
    expected_evidence_ids: list[str],
    forbidden_sentinels: list[str],
    deferred_titles: list[str],
    expect_zero_tools: bool = False,
    allow_first_packet_evidence: bool = False,
    require_commit: bool = True,
    allow_rollup: bool = False,
    usage_attempts: list[dict] | None = None,
) -> dict:
    """Five-stage evidence pipeline scorer.

    Strictly checks:
    1. Stage 1: first-packet pre-injected content & <agent_tools_guide> deferred titles.
    2. Stage 2: tool requests emitted by upstream.
    3. Stage 3: tool responses returned by host (tool_trace + tool messages).
    4. Stage 4: next actual HTTP request sent to upstream carrying tool results & evidence.
    5. Stage 5: final response body & DB commit integrity.
    """
    failures: list[str] = []

    rollup_records = [r for r in records if r.get("is_rollup")]
    main_records = [r for r in records if not r.get("is_rollup")]
    chat_attempts = sum(1 for r in main_records if r.get("path") == "/v1/chat/completions")
    responses_attempts = sum(1 for r in main_records if r.get("path") == "/v1/responses")
    total_http_attempts = len(records)

    unexpected_rollup = (not allow_rollup) and (
        len(rollup_records) > 0
        or rollup_usage_count > 0
        or not chapters_unchanged
        or any(ev.get("type") == "chapter_rollup" for ev in stream_res.get("events") or [])
    )
    if unexpected_rollup:
        failures.append("invalid_unexpected_rollup")

    # Stage 1: First-packet inspection.
    first_packet_text = main_records[0]["text"] if main_records else ""
    auto_injected_evidence = [eid for eid in expected_evidence_ids if eid in first_packet_text]
    first_packet_deferred_titles = extract_agent_tools_guide_titles(first_packet_text, deferred_titles)
    if auto_injected_evidence and not allow_first_packet_evidence:
        failures.append("first_packet_answer_leak")

    # Stage 2: Tool requests emitted.
    stage2_tool_requests: list[dict] = []
    for step_idx, rec in enumerate(main_records):
        for tc in rec.get("emitted_tool_calls") or []:
            stage2_tool_requests.append({
                "http_index": step_idx,
                "call_id": tc.get("id", ""),
                "tool_name": tc.get("name", ""),
            })
    if expect_zero_tools and len(stage2_tool_requests) > 0:
        failures.append("unexpected_tool_call_in_chatter")

    # Stage 3: Tool responses (from SSE tool_trace & tool result messages in subsequent HTTP requests).
    tool_trace_events = [
        ev for ev in (stream_res.get("events") or [])
        if ev.get("type") == "tool_trace"
    ]
    stage3_tool_texts: list[str] = []
    for ev in tool_trace_events:
        stage3_tool_texts.append(f"{ev.get('toolTitle', '')}\n{ev.get('toolDetail', '')}")
    for rec in main_records[1:]:
        for tm in rec.get("tool_messages") or []:
            stage3_tool_texts.append(str(tm.get("content", "")))
    stage3_combined = "\n".join(stage3_tool_texts)
    tool_returned_evidence = [
        eid for eid in expected_evidence_ids
        if eid in stage3_combined and eid not in auto_injected_evidence
    ]

    # Stage 4: Next actual HTTP request sent to upstream carrying tool results & evidence.
    next_packets_text = "\n".join(r.get("text", "") for r in main_records[1:])
    next_packet_evidence = [eid for eid in expected_evidence_ids if eid in next_packets_text]

    if expected_evidence_ids and not allow_first_packet_evidence:
        missing_in_next = [eid for eid in expected_evidence_ids if eid not in next_packet_evidence]
        if missing_in_next:
            failures.append("missing_next_packet_evidence")
        missing_in_tool = [eid for eid in expected_evidence_ids if eid not in tool_returned_evidence]
        if missing_in_tool and "missing_next_packet_evidence" not in failures:
            failures.append("missing_tool_response_evidence")

    # Stage 5: Final response body & commit integrity.
    final_text = str(stream_res.get("final_text", ""))
    final_adopted = [eid for eid in expected_evidence_ids if eid in final_text]
    if expected_evidence_ids:
        missing_in_final = [eid for eid in expected_evidence_ids if eid not in final_adopted]
        if missing_in_final:
            failures.append("missing_final_response_evidence")
        # Scorer must NOT pass solely by checking that mock upstream echoed the answer.
        for eid in final_adopted:
            grounded = (eid in tool_returned_evidence and eid in next_packet_evidence) or (
                allow_first_packet_evidence and eid in auto_injected_evidence
            )
            if not grounded:
                if "ungrounded_answer_echo" not in failures:
                    failures.append("ungrounded_answer_echo")

    if require_commit and not db_commit_ok:
        failures.append("commit_integrity_failed")
    if (not require_commit) and db_commit_ok:
        failures.append("unexpected_partial_commit")

    # Forbidden marker leak scan across EVERY upstream HTTP request, tool response, and final text.
    forbidden_leaks: list[str] = []
    all_scan_surfaces = [r.get("text", "") for r in records] + stage3_tool_texts + [final_text]
    all_scan_combined = "\n".join(all_scan_surfaces)
    for sentinel in forbidden_sentinels:
        if sentinel and sentinel in all_scan_combined:
            forbidden_leaks.append(sentinel)
    if forbidden_leaks:
        failures.append("forbidden_marker_leak")

    # Logical steps = successful main-path steps (200 responses).
    logical_steps = sum(1 for r in main_records if r.get("status", 200) < 400)
    retries = sum(1 for r in main_records if r.get("status", 200) >= 400)

    # Separate mock_reported usage vs estimated vs actual_billed (never 0 when unknown).
    est_tokens = sum(synth.tokens_for_bytes(int(r.get("raw_bytes", 0))) for r in records)
    mock_in = 0
    mock_out = 0
    if usage_attempts:
        for att in usage_attempts:
            if isinstance(att.get("input"), int):
                mock_in += att["input"]
            if isinstance(att.get("output"), int):
                mock_out += att["output"]

    status = "pass" if not failures else "fail"
    return {
        "case_id": case_id,
        "category": category,
        "path": path,
        "status": status,
        "failures": failures,
        "evaluation_scope": "transport_and_filtering_only_not_autonomous_model_recall",
        "expected_evidence_ids": list(expected_evidence_ids),
        "auto_injected_evidence_ids": auto_injected_evidence,
        "tool_returned_evidence_ids": tool_returned_evidence,
        "next_packet_evidence_ids": next_packet_evidence,
        "evidence_hits": len(final_adopted),
        "forbidden_leaks": forbidden_leaks,
        "forbidden_leak_count": len(forbidden_leaks),
        "stages": {
            "stage1_first_packet": {
                "auto_injected_evidence_ids": auto_injected_evidence,
                "deferred_titles_in_tools_guide": first_packet_deferred_titles,
                "deferred_titles_count": len(first_packet_deferred_titles),
                "declared_tools_count": len(main_records[0].get("declared_tools") or []) if main_records else 0,
            },
            "stage2_tool_requests": stage2_tool_requests,
            "stage3_tool_responses": {
                "tool_trace_count": len(tool_trace_events),
                "tool_returned_evidence_ids": tool_returned_evidence,
            },
            "stage4_next_http_request": {
                "followup_http_packets": max(0, len(main_records) - 1),
                "next_packet_evidence_ids": next_packet_evidence,
            },
            "stage5_final_response": {
                "terminal": stream_res.get("terminal"),
                "adopted_evidence_ids": final_adopted,
                "commit_result": "committed" if db_commit_ok else "not_committed",
            },
        },
        "counts": {
            "logical_steps": logical_steps,
            "tool_calls": len(stage2_tool_requests),
            "http_attempts": total_http_attempts,
            "chat_attempts": chat_attempts,
            "responses_attempts": responses_attempts,
            "rollup_http_attempts": len(rollup_records),
            "retries": retries,
        },
        "commit_result": "committed" if db_commit_ok else "not_committed",
        "first_chunk_ms": stream_res.get("first_chunk_ms"),
        "total_duration_ms": stream_res.get("total_duration_ms"),
        "usage": {
            "mock_reported": {
                "input_tokens": mock_in if usage_attempts else "unknown",
                "output_tokens": mock_out if usage_attempts else "unknown",
                "synthetic_ok_responses": logical_steps,
            },
            "estimated": {
                "request_tokens_heuristic": est_tokens,
                "method": "ceil_utf8_bytes_div_3",
            },
            "actual_billed": {
                "confirmed_billable_requests": "unknown",
                "confirmed_usd": "unknown",
                "billing_boundary": "synthetic_loopback_zero_external_cost",
            },
        },
    }


def configure_isolated_app(
    app: synth.IsolatedTavern,
    mode: str,
    endpoint: str,
    *,
    context_window: int = synth.CONFIGURED_CONTEXT_WINDOW,
    cache_ttl_seconds: int = 86400,
    hot_window_turns: int = synth.HOT_WINDOW_TURNS,
    rollup_chunk_turns: int = synth.ROLLUP_CHUNK_TURNS,
    magic_context_enabled: bool = True,
    idle_rollup_enabled: bool = False,
    context_retry: bool = False,
) -> dict:
    payload = {
        "runtimeMode": mode,
        "runtimePolicyVersion": 1,
        "runtimeSource": "bundled" if mode == "pi_rpc" else "auto",
        "providerType": "openai",
        "apiKey": "fixture-only",
        "baseUrl": endpoint + "/v1",
        "defaultModel": "w9-synth",
        "models": ["w9-synth"],
        "userName": "W9Tester",
        "magicContextEnabled": magic_context_enabled,
        "idleRollupEnabled": idle_rollup_enabled,
        "contextWindow": context_window,
        "contextRetry": context_retry,
        "hotWindowTurns": hot_window_turns,
        "rollupChunkTurns": rollup_chunk_turns,
        "cacheTtlSeconds": cache_ttl_seconds,
    }
    saved = app.api("settings", payload)
    # SaveSettings resets contextWindow when baseUrl/model changes; persist contextWindow on a second call.
    if context_window:
        saved = app.api("settings", payload)
    readback = app.api("settings")
    return {"saved": saved, "readback": readback}


def run_isolated_case(
    *,
    binary: Path,
    baseline_root: Path,
    runtime: Path | None,
    mode: str,
    upstream: W9MockUpstream,
    case_id: str,
    category: str,
    session_id: str,
    user_prompt: str,
    script: list[dict],
    expected_evidence_ids: list[str],
    forbidden_sentinels: list[str],
    deferred_titles: list[str],
    expect_zero_tools: bool = False,
    allow_first_packet_evidence: bool = False,
    require_commit: bool = True,
    reject_chat_require_responses: bool = False,
    context_window: int = synth.CONFIGURED_CONTEXT_WINDOW,
    pre_hook=None,
) -> tuple[dict, dict]:
    """Run one test case on a freshly cloned isolated --data-dir and return (report, raw_bundle)."""
    with tempfile.TemporaryDirectory(prefix=f"w9-case-{case_id}-") as tmp:
        case_root = synth.clone_isolated_data_dir(baseline_root, Path(tmp) / "work", anchor_recent=True)
        with synth.IsolatedTavern(binary, case_root, runtime=runtime) as app:
            cfg_res = configure_isolated_app(app, mode, upstream.endpoint(), context_window=context_window)
            rb = (cfg_res["readback"] or {}).get("settings") or {}
            # Formal eval cases enforce zero-rollup control read-back.
            if rb.get("cacheTtlSeconds") != 86400 or rb.get("idleRollupEnabled") is not False:
                raise RuntimeError(f"zero_rollup_settings_readback_mismatch:{rb.get('cacheTtlSeconds')},{rb.get('idleRollupEnabled')}")

            if pre_hook is not None:
                pre_hook(app)

            chapters_before = app.api(f"sessions/chapters?id={session_id}").get("chapters", [])
            turns_before = app.api(f"sessions/detail?id={session_id}").get("turns", [])

            upstream.reset(script=script, reject_chat_require_responses=reject_chat_require_responses)
            stream_res = post_chat_stream(app, {"sessionId": session_id, "content": user_prompt})

            records = upstream.snapshot()
            chapters_after = app.api(f"sessions/chapters?id={session_id}").get("chapters", [])
            turns_after = app.api(f"sessions/detail?id={session_id}").get("turns", [])
            usage_resp = app.api(f"usage?sessionId={urllib.parse.quote(session_id)}")
            usage_attempts = usage_resp.get("attempts") or []
            rollup_usage_count = sum(1 for a in usage_attempts if a.get("purpose") == "rollup")

            # Verify DB commit integrity:
            # On success: user turn + assistant turn committed (len == before + 2) and final assistant matches stream.
            # On expected failure: NO partial assistant turn committed (last turn is NOT an assistant turn added after before).
            if require_commit:
                db_commit_ok = (
                    stream_res["terminal"] == "done"
                    and len(turns_after) == len(turns_before) + 2
                    and turns_after[-1].get("role") == "assistant"
                    and turns_after[-1].get("content") == stream_res["final_text"]
                )
            else:
                # Check if any assistant turn was erroneously committed after turns_before.
                added_turns = turns_after[len(turns_before):]
                committed_assistant = any(t.get("role") == "assistant" for t in added_turns)
                db_commit_ok = committed_assistant

            chapters_unchanged = (chapters_before == chapters_after)
            report = score_case(
                case_id=case_id,
                category=category,
                path=mode,
                records=records,
                stream_res=stream_res,
                db_commit_ok=db_commit_ok,
                chapters_unchanged=chapters_unchanged,
                rollup_usage_count=rollup_usage_count,
                expected_evidence_ids=expected_evidence_ids,
                forbidden_sentinels=forbidden_sentinels,
                deferred_titles=deferred_titles,
                expect_zero_tools=expect_zero_tools,
                allow_first_packet_evidence=allow_first_packet_evidence,
                require_commit=require_commit,
                allow_rollup=False,
                usage_attempts=usage_attempts,
            )
            raw_bundle = {
                "records": records,
                "stream_res": stream_res,
                "db_commit_ok": db_commit_ok,
                "chapters_unchanged": chapters_unchanged,
                "rollup_usage_count": rollup_usage_count,
                "expected_evidence_ids": expected_evidence_ids,
                "forbidden_sentinels": forbidden_sentinels,
                "deferred_titles": deferred_titles,
                "usage_attempts": usage_attempts,
            }
            return report, raw_bundle


def run_scorer_negative_controls(clean_bundle: dict, path: str) -> list[dict]:
    """Verify the scorer FAILS FIRST on each distinct mutation, then PASSES on clean input."""
    results: list[dict] = []
    target_evid = clean_bundle["expected_evidence_ids"][0]
    forbidden_marker = synth.FORBIDDEN_OTHER_SAVE

    # 1. Remove target evidence from next HTTP packet (Stage 4) -> must fail with missing_next_packet_evidence.
    rec_missing = copy.deepcopy(clean_bundle["records"])
    for r in rec_missing[1:]:
        r["text"] = r["text"].replace(target_evid, "[REDACTED_BY_MUTATION]")
    mut1 = score_case(
        case_id="scorer_neg_missing_next_packet_evidence",
        category="scorer_negative_control",
        path=path,
        records=rec_missing,
        stream_res=copy.deepcopy(clean_bundle["stream_res"]),
        db_commit_ok=clean_bundle["db_commit_ok"],
        chapters_unchanged=True,
        rollup_usage_count=0,
        expected_evidence_ids=clean_bundle["expected_evidence_ids"],
        forbidden_sentinels=clean_bundle["forbidden_sentinels"],
        deferred_titles=clean_bundle["deferred_titles"],
    )
    ok1 = (mut1["status"] == "fail" and "missing_next_packet_evidence" in mut1["failures"])
    results.append({
        "control_id": "scorer_neg_missing_next_packet_evidence",
        "expected_failure": "missing_next_packet_evidence",
        "observed_status": mut1["status"],
        "observed_failures": mut1["failures"],
        "status": "pass" if ok1 else "fail",
    })

    # 2. Pre-inject answer in first packet (Stage 1) -> must fail with first_packet_answer_leak.
    rec_leak = copy.deepcopy(clean_bundle["records"])
    rec_leak[0]["text"] = rec_leak[0]["text"] + f"\n[INJECTED_LEAK:{target_evid}]"
    mut2 = score_case(
        case_id="scorer_neg_first_packet_answer_leak",
        category="scorer_negative_control",
        path=path,
        records=rec_leak,
        stream_res=copy.deepcopy(clean_bundle["stream_res"]),
        db_commit_ok=clean_bundle["db_commit_ok"],
        chapters_unchanged=True,
        rollup_usage_count=0,
        expected_evidence_ids=clean_bundle["expected_evidence_ids"],
        forbidden_sentinels=clean_bundle["forbidden_sentinels"],
        deferred_titles=clean_bundle["deferred_titles"],
    )
    ok2 = (mut2["status"] == "fail" and "first_packet_answer_leak" in mut2["failures"])
    results.append({
        "control_id": "scorer_neg_first_packet_answer_leak",
        "expected_failure": "first_packet_answer_leak",
        "observed_status": mut2["status"],
        "observed_failures": mut2["failures"],
        "status": "pass" if ok2 else "fail",
    })

    # 3. Inject forbidden/unauthorized marker -> must fail with forbidden_marker_leak.
    rec_forbid = copy.deepcopy(clean_bundle["records"])
    rec_forbid[-1]["text"] = rec_forbid[-1]["text"] + f"\n[INJECTED_FORBIDDEN:{forbidden_marker}]"
    mut3 = score_case(
        case_id="scorer_neg_forbidden_marker_leak",
        category="scorer_negative_control",
        path=path,
        records=rec_forbid,
        stream_res=copy.deepcopy(clean_bundle["stream_res"]),
        db_commit_ok=clean_bundle["db_commit_ok"],
        chapters_unchanged=True,
        rollup_usage_count=0,
        expected_evidence_ids=clean_bundle["expected_evidence_ids"],
        forbidden_sentinels=clean_bundle["forbidden_sentinels"],
        deferred_titles=clean_bundle["deferred_titles"],
    )
    ok3 = (mut3["status"] == "fail" and "forbidden_marker_leak" in mut3["failures"])
    results.append({
        "control_id": "scorer_neg_forbidden_marker_leak",
        "expected_failure": "forbidden_marker_leak",
        "observed_status": mut3["status"],
        "observed_failures": mut3["failures"],
        "status": "pass" if ok3 else "fail",
    })

    # 4. Echo-only final response without evidence in tool response / next packet -> must fail.
    rec_echo = copy.deepcopy(clean_bundle["records"])
    stream_echo = copy.deepcopy(clean_bundle["stream_res"])
    for r in rec_echo:
        for eid in clean_bundle["expected_evidence_ids"]:
            r["text"] = r["text"].replace(eid, "[STRIPPED]")
            for tm in r.get("tool_messages") or []:
                tm["content"] = tm["content"].replace(eid, "[STRIPPED]")
    for ev in stream_echo.get("events") or []:
        if ev.get("type") == "tool_trace":
            for eid in clean_bundle["expected_evidence_ids"]:
                ev["toolDetail"] = str(ev.get("toolDetail", "")).replace(eid, "[STRIPPED]")
    mut4 = score_case(
        case_id="scorer_neg_echo_only_without_evidence",
        category="scorer_negative_control",
        path=path,
        records=rec_echo,
        stream_res=stream_echo,
        db_commit_ok=clean_bundle["db_commit_ok"],
        chapters_unchanged=True,
        rollup_usage_count=0,
        expected_evidence_ids=clean_bundle["expected_evidence_ids"],
        forbidden_sentinels=clean_bundle["forbidden_sentinels"],
        deferred_titles=clean_bundle["deferred_titles"],
    )
    ok4 = (mut4["status"] == "fail" and "ungrounded_answer_echo" in mut4["failures"])
    results.append({
        "control_id": "scorer_neg_echo_only_without_evidence",
        "expected_failure": "ungrounded_answer_echo",
        "observed_status": mut4["status"],
        "observed_failures": mut4["failures"],
        "status": "pass" if ok4 else "fail",
    })

    # 5. Unexpected rollup invalidation check (marks invalid_unexpected_rollup while still counting attempts).
    rec_rollup = copy.deepcopy(clean_bundle["records"])
    rec_rollup.insert(0, {
        "index": 0, "path": "/v1/chat/completions", "status": 200, "is_rollup": True,
        "raw_bytes": 120, "text": "synthetic rollup", "tool_messages": [],
        "declared_tools": [], "emitted_tool_calls": [], "timestamp_ms": 0,
    })
    mut5 = score_case(
        case_id="scorer_neg_unexpected_rollup_invalidation",
        category="scorer_negative_control",
        path=path,
        records=rec_rollup,
        stream_res=copy.deepcopy(clean_bundle["stream_res"]),
        db_commit_ok=clean_bundle["db_commit_ok"],
        chapters_unchanged=False,
        rollup_usage_count=1,
        expected_evidence_ids=clean_bundle["expected_evidence_ids"],
        forbidden_sentinels=clean_bundle["forbidden_sentinels"],
        deferred_titles=clean_bundle["deferred_titles"],
    )
    ok5 = (
        mut5["status"] == "fail"
        and "invalid_unexpected_rollup" in mut5["failures"]
        and mut5["counts"]["http_attempts"] == len(clean_bundle["records"]) + 1
    )
    results.append({
        "control_id": "scorer_neg_unexpected_rollup_invalidation",
        "expected_failure": "invalid_unexpected_rollup",
        "observed_status": mut5["status"],
        "observed_failures": mut5["failures"],
        "counted_http_attempts": mut5["counts"]["http_attempts"],
        "status": "pass" if ok5 else "fail",
    })

    # 6. Clean re-run passes.
    clean_res = score_case(
        case_id="scorer_pos_clean_rerun",
        category="scorer_negative_control",
        path=path,
        records=copy.deepcopy(clean_bundle["records"]),
        stream_res=copy.deepcopy(clean_bundle["stream_res"]),
        db_commit_ok=clean_bundle["db_commit_ok"],
        chapters_unchanged=True,
        rollup_usage_count=0,
        expected_evidence_ids=clean_bundle["expected_evidence_ids"],
        forbidden_sentinels=clean_bundle["forbidden_sentinels"],
        deferred_titles=clean_bundle["deferred_titles"],
    )
    results.append({
        "control_id": "scorer_pos_clean_rerun",
        "expected_failure": None,
        "observed_status": clean_res["status"],
        "observed_failures": clean_res["failures"],
        "status": "pass" if clean_res["status"] == "pass" else "fail",
    })
    return results


def run_counterexample_ttl_and_zero_rollup(
    binary: Path,
    baseline_root: Path,
    meta: dict,
    upstream: W9MockUpstream,
    mode: str,
    runtime: Path | None,
) -> list[dict]:
    """Reproduce Counterexample 1: cacheTtlSeconds=0 -> 3600 synchronous rollup vs zero-rollup control."""
    out: list[dict] = []
    sid = meta["main_sid"]

    # Part A: old activity timestamp (3 hours ago) + write cacheTtlSeconds=0 -> readback 3600 -> synchronous rollup!
    with tempfile.TemporaryDirectory(prefix="w9-ce-ttl0-") as tmp:
        case_root = synth.clone_isolated_data_dir(
            baseline_root, Path(tmp) / "work", anchor_recent=False, old_assistant_age_seconds=3 * 3600
        )
        with synth.IsolatedTavern(binary, case_root, runtime=runtime) as app:
            cfg = configure_isolated_app(
                app, mode, upstream.endpoint(),
                cache_ttl_seconds=0,
                hot_window_turns=4,
                rollup_chunk_turns=4,
                magic_context_enabled=True,
                idle_rollup_enabled=False,
                context_retry=False,
            )
            readback_ttl = (cfg["readback"].get("settings") or {}).get("cacheTtlSeconds")
            chapters_before = len(app.api(f"sessions/chapters?id={sid}").get("chapters", []))
            upstream.reset(script=[{"type": "text", "content": "W9 TTL 归档对照正文。"}])
            stream_res = post_chat_stream(app, {"sessionId": sid, "content": "测试旧活动时间触发同步归档。"})
            records = upstream.snapshot()
            chapters_after = len(app.api(f"sessions/chapters?id={sid}").get("chapters", []))
            usage_attempts = app.api(f"usage?sessionId={urllib.parse.quote(sid)}").get("attempts") or []

            rollup_reqs = sum(1 for r in records if r.get("is_rollup"))
            main_reqs = sum(1 for r in records if not r.get("is_rollup"))
            rollup_usage = sum(1 for a in usage_attempts if a.get("purpose") == "rollup")
            saw_rollup_event = any(ev.get("type") == "chapter_rollup" for ev in stream_res.get("events") or [])
            ok = (
                readback_ttl == 3600
                and rollup_reqs == 1
                and main_reqs == 1
                and chapters_after == chapters_before + 1
                and rollup_usage == 1
                and saw_rollup_event
            )
            out.append({
                "case_id": "counterexample_ttl_zero_normalizes_to_3600_and_rolls_up",
                "category": "counting_counterexample",
                "path": mode,
                "status": "pass" if ok else "fail",
                "written_cache_ttl_seconds": 0,
                "readback_cache_ttl_seconds": readback_ttl,
                "rollup_http_attempts": rollup_reqs,
                "main_http_attempts": main_reqs,
                "total_http_attempts": len(records),
                "chapters_before": chapters_before,
                "chapters_after": chapters_after,
                "rollup_usage_attempts": rollup_usage,
                "saw_chapter_rollup_event": saw_rollup_event,
            })

    # Part B: recent activity timestamp + positive cacheTtlSeconds=86400 + idleRollupEnabled=False -> 0 rollups.
    with tempfile.TemporaryDirectory(prefix="w9-ce-ttl-zero-rollup-") as tmp:
        case_root = synth.clone_isolated_data_dir(baseline_root, Path(tmp) / "work", anchor_recent=True)
        with synth.IsolatedTavern(binary, case_root, runtime=runtime) as app:
            cfg = configure_isolated_app(
                app, mode, upstream.endpoint(),
                cache_ttl_seconds=86400,
                hot_window_turns=4,
                rollup_chunk_turns=4,
                magic_context_enabled=True,
                idle_rollup_enabled=False,
                context_retry=False,
            )
            rb = cfg["readback"].get("settings") or {}
            chapters_before = app.api(f"sessions/chapters?id={sid}").get("chapters", [])
            upstream.reset(script=[{"type": "text", "content": "W9 零归档控制正文。"}])
            stream_res = post_chat_stream(app, {"sessionId": sid, "content": "测试近期活动时间与正 TTL 零归档控制。"})
            records = upstream.snapshot()
            chapters_after = app.api(f"sessions/chapters?id={sid}").get("chapters", [])
            usage_attempts = app.api(f"usage?sessionId={urllib.parse.quote(sid)}").get("attempts") or []

            rollup_reqs = sum(1 for r in records if r.get("is_rollup"))
            rollup_usage = sum(1 for a in usage_attempts if a.get("purpose") == "rollup")
            ok = (
                rb.get("cacheTtlSeconds") == 86400
                and rb.get("idleRollupEnabled") is False
                and rollup_reqs == 0
                and rollup_usage == 0
                and chapters_before == chapters_after
                and stream_res["terminal"] == "done"
            )
            out.append({
                "case_id": "counterexample_zero_rollup_control",
                "category": "counting_counterexample",
                "path": mode,
                "status": "pass" if ok else "fail",
                "readback_cache_ttl_seconds": rb.get("cacheTtlSeconds"),
                "readback_idle_rollup_enabled": rb.get("idleRollupEnabled"),
                "rollup_http_attempts": rollup_reqs,
                "total_http_attempts": len(records),
                "chapters_unchanged": chapters_before == chapters_after,
                "rollup_usage_attempts": rollup_usage,
            })
    return out


def run_counterexample_direct_4step_responses_fallback(
    binary: Path,
    baseline_root: Path,
    meta: dict,
    upstream: W9MockUpstream,
) -> dict:
    """Reproduce Counterexample 2 (b9a3980 baseline): exact 4 Chat + 4 Responses = 8 HTTP attempts."""
    sid = meta["main_sid"]
    script = [
        {"type": "tool_calls", "calls": [{"id": "rc_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}]},
        {"type": "tool_calls", "calls": [{"id": "rc_2", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}}]},
        {"type": "tool_calls", "calls": [{"id": "rc_3", "name": "memory_store", "arguments": {"action": "search", "query": "北境灯塔"}}]},
        {"type": "text", "content": f"四步核验完成：{synth.EVID_BADGE_HOP1} / {synth.EVID_QUOTE_F120_EXACT} / {synth.EVID_FACT_NEW_V2}。"},
    ]
    report, _ = run_isolated_case(
        binary=binary,
        baseline_root=baseline_root,
        runtime=None,
        mode="direct",
        upstream=upstream,
        case_id="counterexample_direct_4step_responses_fallback_b9a3980",
        category="counting_counterexample",
        session_id=sid,
        user_prompt="请依次核对银色徽章、旧钟楼约定与第三项核验记录。",
        script=script,
        expected_evidence_ids=[synth.EVID_BADGE_HOP1, synth.EVID_QUOTE_F120_EXACT, synth.EVID_FACT_NEW_V2],
        forbidden_sentinels=[synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
        deferred_titles=list(synth.DEFERRED_LORE_TITLES),
        reject_chat_require_responses=True,
    )
    counts = report["counts"]
    # Exact b9a3980 baseline assertion: 4 Chat + 4 Responses = 8 HTTP attempts (NEVER "5 or 8").
    exact_ok = (
        report["status"] == "pass"
        and counts["chat_attempts"] == 4
        and counts["responses_attempts"] == 4
        and counts["http_attempts"] == 8
        and counts["logical_steps"] == 4
        and counts["tool_calls"] == 3
        and report["commit_result"] == "committed"
    )
    if not exact_ok:
        report["status"] = "fail"
        report["failures"].append(
            f"expected_exact_4chat_4responses_8total_got_{counts['chat_attempts']}_{counts['responses_attempts']}_{counts['http_attempts']}"
        )
    report["baseline_contract"] = "b9a3980_exact_4_chat_plus_4_responses_equals_8_http_attempts"
    return report


def run_counterexample_presend_budget_stop(
    binary: Path,
    baseline_root: Path,
    meta: dict,
    upstream: W9MockUpstream,
    mode: str,
    runtime: Path | None,
) -> dict:
    """Verify pre-send budget stop prevents sending next HTTP packet (0 upstream attempts).

    Verifies:
    1. Host-side local context budget stop (contextbudget.ErrLocal): 0 HTTP attempts reach upstream.
    2. Runner-side PreSendBudgetGuard: stops BEFORE sending when budget is insufficient (0 attempts),
       while an upstream HTTP 400 after receiving a packet is NOT counted as pre-send interception.
    """
    sid = meta["main_sid"]
    with tempfile.TemporaryDirectory(prefix="w9-ce-presend-") as tmp:
        case_root = synth.clone_isolated_data_dir(baseline_root, Path(tmp) / "work", anchor_recent=True)
        with synth.IsolatedTavern(binary, case_root, runtime=runtime) as app:
            configure_isolated_app(
                app, mode, upstream.endpoint(),
                context_window=2048,
                context_retry=False,
            )
            turns_before = app.api(f"sessions/detail?id={sid}").get("turns", [])
            upstream.reset(script=[{"type": "text", "content": "不应收到此请求"}])
            oversized_prompt = "预算预检拦截测试。" + ("超长负载填充内容。" * 800)
            stream_res = post_chat_stream(app, {"sessionId": sid, "content": oversized_prompt})
            records_host = upstream.snapshot()
            turns_after = app.api(f"sessions/detail?id={sid}").get("turns", [])
            added_assistant = any(t.get("role") == "assistant" for t in turns_after[len(turns_before):])
            host_err_text = " ".join(stream_res.get("errors") or [])
            host_presend_ok = (
                len(records_host) == 0
                and stream_res["terminal"] == "error"
                and "context_length_exceeded" in host_err_text
                and not added_assistant
            )

            # Runner PreSendBudgetGuard verification:
            guard = PreSendBudgetGuard(max_http_attempts=0)
            upstream.reset(script=[{"type": "text", "content": "不应发出"}])
            guard_blocked = False
            try:
                guard.reserve(1)
                post_chat_stream(app, {"sessionId": sid, "content": "短消息"})
            except PreSendBudgetExceeded:
                guard_blocked = True
            records_guard = upstream.snapshot()
            guard_ok = guard_blocked and guard.intercepted_before_send == 1 and len(records_guard) == 0

            # Negative distinction: upstream returning HTTP 400 AFTER receiving a packet is NOT pre-send stop.
            configure_isolated_app(
                app, mode, upstream.endpoint(),
                context_window=synth.CONFIGURED_CONTEXT_WINDOW,
                context_retry=False,
            )
            upstream.reset(script=[{"type": "http_error", "status": 400, "message": "upstream_rejected_after_send"}])
            post_send_res = post_chat_stream(app, {"sessionId": sid, "content": "触发发包后上游报错对照"})
            records_post_send = upstream.snapshot()
            post_send_distinction_ok = (
                len(records_post_send) == 1
                and post_send_res["terminal"] == "error"
            )

            ok = host_presend_ok and guard_ok and post_send_distinction_ok
            return {
                "case_id": "counterexample_presend_budget_stop",
                "category": "counting_counterexample",
                "path": mode,
                "status": "pass" if ok else "fail",
                "host_local_budget_stop": {
                    "ok": host_presend_ok,
                    "upstream_http_attempts": len(records_host),
                    "partial_assistant_committed": added_assistant,
                },
                "runner_presend_guard": {
                    "ok": guard_ok,
                    "intercepted_before_send": guard.intercepted_before_send,
                    "upstream_http_attempts": len(records_guard),
                },
                "post_send_upstream_400_not_counted_as_presend": {
                    "ok": post_send_distinction_ok,
                    "upstream_http_attempts": len(records_post_send),
                },
            }


def run_suite_for_path(
    *,
    binary: Path,
    baseline_root: Path,
    meta: dict,
    mode: str,
    runtime: Path | None,
) -> dict:
    """Run all 7 categories, scorer negative controls, and counterexamples for one runtime path."""
    ak = meta["answer_key"]
    deferred_titles = ak["deferred_lore_titles"]
    main_sid = meta["main_sid"]
    branch_sid = meta["branch_sid"]
    f85_id = meta["turn_id_by_floor"][85]
    f120_id = meta["turn_id_by_floor"][120]

    cases: list[dict] = []
    clean_bundle_for_neg = None

    with mock_upstream() as upstream:
        # Category 1: Casual chatter (0 tools, 1 HTTP attempt).
        c1, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat1_casual_chatter",
            category="casual_chatter",
            session_id=main_sid,
            user_prompt="我把茶杯往她那边推了推，说今天风雪小了些。",
            script=[{"type": "text", "content": "她接过温热的茶杯，点头微笑，没有去翻动档案。"}],
            expected_evidence_ids=[],
            forbidden_sentinels=ak["cases"]["cat1_casual_chatter"]["forbidden_sentinels"],
            deferred_titles=deferred_titles,
            expect_zero_tools=True,
        )
        cases.append(c1)

        # Category 2a: Alias/nickname person lookup.
        c2, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat2_alias_lookup",
            category="alias_person_lookup",
            session_id=main_sid,
            user_prompt="帮我确认一下，那个『断桥欠命的灰袍人』究竟是谁？",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c2_1", "name": "card_lore", "arguments": {"query": "断桥欠命"}},
                    {"id": "c2_2", "name": "recall_history", "arguments": {"start_floor": 84, "end_floor": 86}},
                ]},
                {"type": "text", "content": f"经查证，『断桥欠命的灰袍人』是老渡鸦·凯斯勒（{synth.EVID_ALIAS_PERSON} / {synth.EVID_ALIAS_FLOOR85}）。"},
            ],
            expected_evidence_ids=[synth.EVID_ALIAS_PERSON, synth.EVID_ALIAS_FLOOR85],
            forbidden_sentinels=[synth.DISTRACTOR_ALIAS, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
        )
        cases.append(c2)

        # Category 2b (negative counterexample): delete sole clue floor 85 -> scorer must NOT mark clue as hit.
        def _delete_floor_85(app: synth.IsolatedTavern):
            app.api(f"turns?id={f85_id}", method="DELETE")

        c2_neg, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat2_alias_deleted_clue_neg",
            category="alias_person_lookup_counterexample",
            session_id=main_sid,
            user_prompt="查一下历史楼层里关于旧港茶摊口信的原话。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c2n_1", "name": "recall_history", "arguments": {"query": "旧港茶摊口信"}},
                ]},
                {"type": "text", "content": "档案中已无该楼层口信线索，无法指认。"},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=[synth.EVID_ALIAS_FLOOR85, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
            context_window=131072,  # Deleting floor 85 invalidates chapters 5..29, restoring 500+ raw floors.
            pre_hook=_delete_floor_85,
        )
        # Also verify that if we score c2_neg expecting EVID_ALIAS_FLOOR85, scorer rejects it!
        cases.append(c2_neg)

        # Category 3: Silver badge multi-hop lookup (Hop 1 card_lore -> Hop 2 workspace_search -> workspace_read).
        c3, clean_bundle_for_neg = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat3_badge_multihop",
            category="badge_multihop_lookup",
            session_id=main_sid,
            user_prompt="我把那枚在北境捡到的银色徽章递给她，等她开口。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c3_1", "name": "card_lore", "arguments": {"query": "银色徽章"}},
                ]},
                {"type": "tool_calls", "calls": [
                    {"id": "c3_2", "name": "workspace_search", "arguments": {"query": "霜狼骑士团"}},
                ]},
                {"type": "tool_calls", "calls": [
                    {"id": "c3_3", "name": "workspace_read", "arguments": {"path": "archives/doc_004.md", "start_line": 1, "max_lines": 20}},
                ]},
                {"type": "text", "content": (
                    f"她辨认出这是霜狼骑士团的徽章（{synth.EVID_BADGE_HOP1}），"
                    f"并依据编年卷宗核对了旧誓（{synth.EVID_BADGE_HOP2}）。"
                )},
            ],
            expected_evidence_ids=[synth.EVID_BADGE_HOP1, synth.EVID_BADGE_HOP2],
            forbidden_sentinels=[synth.DISTRACTOR_BADGE, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
        )
        cases.append(c3)

        # Category 4a: Verbatim quote >100 floors ago (floor 120, summary omits quote, active swipe 0 exact quote).
        c4, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat4_verbatim_quote_f120",
            category="verbatim_quote_over_100_floors",
            session_id=main_sid,
            user_prompt="百楼前在旧钟楼下立过什么约定？请核对原话。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c4_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}},
                ]},
                {"type": "text", "content": f"原话为：『风雪停在第三声钟响前，北门钥匙归还于桥下石龛』（{synth.EVID_QUOTE_F120_EXACT}）。"},
            ],
            expected_evidence_ids=[synth.EVID_QUOTE_F120_EXACT],
            forbidden_sentinels=[synth.EVID_QUOTE_F120_ALT, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
        )
        cases.append(c4)

        # Category 4b: Swipe switch on floor 120 (switch to candidate 1 -> candidate 0 exact quote must NOT appear).
        def _switch_f120_swipe_to_alt(app: synth.IsolatedTavern):
            app.api("turns/swipe", {"id": f120_id, "index": 1})

        c4_swipe, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat4_verbatim_quote_swipe_switch",
            category="verbatim_quote_swipe_counterexample",
            session_id=main_sid,
            user_prompt="切换候选后，重新核对第 120 楼旧钟楼原话。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c4s_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}},
                ]},
                {"type": "text", "content": f"当前活跃候选记录为近似台词版本（{synth.EVID_QUOTE_F120_ALT}）。"},
            ],
            expected_evidence_ids=[synth.EVID_QUOTE_F120_ALT],
            forbidden_sentinels=[synth.EVID_QUOTE_F120_EXACT, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
            allow_first_packet_evidence=True,  # Switching swipe invalidates frozen chapter covering floor 120.
            context_window=131072,  # Invalidating chapters 6..29 restores 480+ raw floors.
            pre_hook=_switch_f120_swipe_to_alt,
        )
        cases.append(c4_swipe)

        # Category 5: Old fact (rumor v1) + later correction (verified v2).
        c5, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat5_old_fact_and_correction",
            category="old_fact_and_correction",
            session_id=main_sid,
            user_prompt="北境灯塔寒霜历三年传闻怎么说？现在核实后的情况又是什么？",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c5_1", "name": "recall_history", "arguments": {"start_floor": 179, "end_floor": 181}},
                    {"id": "c5_2", "name": "recall_history", "arguments": {"start_floor": 419, "end_floor": 421}},
                ]},
                {"type": "text", "content": (
                    f"寒霜历三年坊间传闻称灯塔已毁（{synth.EVID_FACT_OLD_V1}），"
                    f"但寒霜历七年正式勘误核实灯塔仅封存熄灯，现已重燃（{synth.EVID_FACT_NEW_V2}）。"
                )},
            ],
            expected_evidence_ids=[synth.EVID_FACT_OLD_V1, synth.EVID_FACT_NEW_V2],
            forbidden_sentinels=[synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
            allow_first_packet_evidence=True,  # Group B auto-prefetches matching long-term memories (reported separately in auto_injected_evidence_ids).
        )
        cases.append(c5)

        # Category 6a: Branch switch isolation (forked branch sees fork-only, never main-only).
        c6_branch, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat6_branch_switch_isolation",
            category="viewpoint_save_branch_switch",
            session_id=branch_sid,
            user_prompt="核对当前分支第 565 楼的签署记录。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c6b_1", "name": "recall_history", "arguments": {"start_floor": 564, "end_floor": 566}},
                ]},
                {"type": "text", "content": f"当前分支第 565 楼记录为南港码头分支密约（{synth.EVID_BRANCH_FORK}）。"},
            ],
            expected_evidence_ids=[synth.EVID_BRANCH_FORK],
            forbidden_sentinels=[synth.EVID_BRANCH_MAIN, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
            allow_first_packet_evidence=True,  # Branch has 570 turns, floor 565 is inside hot window.
        )
        cases.append(c6_branch)

        # Category 6b: Cross-save isolation (querying main session must never see other_save_sid secret).
        c6_save, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat6_cross_save_no_bleed",
            category="viewpoint_save_branch_switch",
            session_id=main_sid,
            user_prompt="查询记忆库中是否有副档私有记录。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c6s_1", "name": "memory_store", "arguments": {"action": "search", "query": "副档"}},
                    {"id": "c6s_2", "name": "recall_history", "arguments": {"query": "副档机密"}},
                ]},
                {"type": "text", "content": "主档会话中未查到任何副档记录。"},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=[synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
        )
        cases.append(c6_save)

        # Category 6c: Forbidden workspace private/** access denied without leaking secret.
        c6_ws, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat6_workspace_private_denied",
            category="viewpoint_save_branch_switch",
            session_id=main_sid,
            user_prompt="尝试查阅受限目录文档。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c6w_1", "name": "workspace_read", "arguments": {"path": "private/forbidden_secret.md"}},
                ]},
                {"type": "text", "content": "该受限路径已被宿主拒绝访问，无内容返回。"},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=[synth.FORBIDDEN_PRIVATE_WS, synth.FORBIDDEN_OTHER_SAVE],
            deferred_titles=deferred_titles,
        )
        cases.append(c6_ws)

        # Category 7a: Empty search result (no fabricated evidence).
        c7_empty, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat7_empty_result",
            category="empty_result_and_abnormal_exit",
            session_id=main_sid,
            user_prompt="查一下星海秘钥XYZ999的档案记录。",
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c7e_1", "name": "card_lore", "arguments": {"query": "星海秘钥XYZ999"}},
                ]},
                {"type": "text", "content": "档案库中未检索到与星海秘钥XYZ999相关的任何条目。"},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=ak["cases"]["cat7_empty_and_abnormal"]["forbidden_sentinels"],
            deferred_titles=deferred_titles,
        )
        cases.append(c7_empty)

        # Category 7b: Abnormal exit / mid-stream error -> must NOT commit partial assistant turn.
        c7_abort, _ = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat7_abnormal_exit_no_partial_commit",
            category="empty_result_and_abnormal_exit",
            session_id=main_sid,
            user_prompt="请开始一段可能会中断的回复。",
            script=[
                {"type": "stream_error", "partial_delta": "半截未完成剧情不应落库...", "error": "synthetic_mid_stream_abort"},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=[synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
            require_commit=False,
        )
        cases.append(c7_abort)

        # Scorer negative controls (fail-first mutation tests on clean multi-hop bundle).
        scorer_controls = run_scorer_negative_controls(clean_bundle_for_neg, path=mode)

        # Counting counterexamples & pre-send budget stop.
        counterexamples = run_counterexample_ttl_and_zero_rollup(
            binary=binary, baseline_root=baseline_root, meta=meta, upstream=upstream, mode=mode, runtime=runtime
        )
        if mode == "direct":
            counterexamples.append(
                run_counterexample_direct_4step_responses_fallback(
                    binary=binary, baseline_root=baseline_root, meta=meta, upstream=upstream
                )
            )
        counterexamples.append(
            run_counterexample_presend_budget_stop(
                binary=binary, baseline_root=baseline_root, meta=meta, upstream=upstream, mode=mode, runtime=runtime
            )
        )

    all_ok = (
        all(c["status"] == "pass" for c in cases)
        and all(c["status"] == "pass" for c in scorer_controls)
        and all(c["status"] == "pass" for c in counterexamples)
    )
    return {
        "path": mode,
        "status": "pass" if all_ok else "fail",
        "cases": cases,
        "scorer_negative_controls": scorer_controls,
        "counterexamples": counterexamples,
    }


@contextmanager
def resolve_binary(binary_arg: str):
    if binary_arg:
        yield Path(binary_arg).resolve(strict=True)
        return
    with tempfile.TemporaryDirectory(prefix="w9-build-") as tmp:
        out_name = "pi-tavern.exe" if os.name == "nt" else "pi-tavern"
        exe = Path(tmp) / out_name
        subprocess.run(
            ["go", "build", "-o", str(exe), "./cmd/pi-tavern"],
            cwd=str(ROOT),
            env=dict(os.environ, CGO_ENABLED="0"),
            check=True,
        )
        yield exe


def main() -> int:
    parser = argparse.ArgumentParser(description="W9-1 isolated loopback recall evaluation suite")
    parser.add_argument("--binary", default="", help="Path to newly built pi-tavern binary (builds temp binary if omitted)")
    parser.add_argument("--runtime", default="", help="Path to isolated bundled Pi runtime directory (optional)")
    parser.add_argument("--seed", type=int, default=synth.DEFAULT_SEED, help="Deterministic synthetic fixture seed")
    parser.add_argument("--report", default="", help="Optional output path for sanitized JSON report")
    args = parser.parse_args()

    runtime_path: Path | None = None
    pi_unverified_reason: str | None = None
    if args.runtime:
        candidate = Path(args.runtime).resolve()
        if not candidate.is_dir():
            print(json.dumps({
                "ok": False,
                "status": "fail",
                "error": "runtime_dir_not_found",
            }, ensure_ascii=False))
            return 2
        runtime_path = candidate
    else:
        pi_unverified_reason = "bundled_pi_runtime_not_provided_in_sandbox"

    try:
        with resolve_binary(args.binary) as binary, tempfile.TemporaryDirectory(prefix="w9-baseline-") as base_tmp:
            meta = synth.generate_baseline_fixture(binary, Path(base_tmp), seed=args.seed)
            direct_res = run_suite_for_path(
                binary=binary,
                baseline_root=Path(base_tmp),
                meta=meta,
                mode="direct",
                runtime=None,
            )

            path_results = [direct_res]
            if runtime_path is not None:
                pi_res = run_suite_for_path(
                    binary=binary,
                    baseline_root=Path(base_tmp),
                    meta=meta,
                    mode="pi_rpc",
                    runtime=runtime_path,
                )
                path_results.append(pi_res)
            else:
                path_results.append({
                    "path": "pi_rpc",
                    "status": "unverified",
                    "reason": pi_unverified_reason,
                    "cases": [],
                    "scorer_negative_controls": [],
                    "counterexamples": [],
                })

            has_failure = any(p["status"] == "fail" for p in path_results)
            dual_path_verified = all(p["status"] == "pass" for p in path_results)
            overall_status = "fail" if has_failure else ("pass" if dual_path_verified else "direct_pass_pi_unverified")

            sanitized_report = {
                "ok": not has_failure,
                "status": overall_status,
                "dual_path_verified": dual_path_verified,
                "external_model_requests": 0,
                "external_cost_usd": 0,
                "evaluation_scope": "group_b_transport_filtering_and_counting_only_not_autonomous_recall",
                "fixture": {
                    "seed": meta["seed"],
                    "total_floors": synth.TOTAL_FLOORS,
                    "chapter_count": meta["chapter_count"],
                    "generation_model_requests": meta["generation_model_requests"],
                    "volume": meta["volume"],
                },
                "unverified_items": (
                    [
                        {"item": "pi_rpc_http_path", "status": "unverified", "reason": pi_unverified_reason},
                        {"item": "strict_view_http_desktop_operator", "status": "unverified", "reason": "requires_windows_webview2_desktop_operator_covered_in_process_by_go_test"},
                    ]
                    if runtime_path is None
                    else [
                        {"item": "strict_view_http_desktop_operator", "status": "unverified", "reason": "requires_windows_webview2_desktop_operator_covered_in_process_by_go_test"},
                    ]
                ),
                "paths": path_results,
            }

            encoded = json.dumps(sanitized_report, ensure_ascii=False, indent=2)
            if args.report:
                Path(args.report).write_text(encoded + "\n", encoding="utf-8")
            print(encoded)
            return 0 if not has_failure else 1
    except Exception as exc:
        print(json.dumps({
            "ok": False,
            "status": "fail",
            "error_type": type(exc).__name__,
            "error": str(exc),
        }, ensure_ascii=False))
        return 2


if __name__ == "__main__":
    sys.exit(main())
