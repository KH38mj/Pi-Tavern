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
import w9_experiment_matrix as w9mat  # noqa: E402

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


_WIN_DRIVE_PATH_RE = re.compile(r"[A-Za-z]:[\\/][^\s'\"<>|]+")
_WIN_UNC_PATH_RE = re.compile(r"\\\\[^\s'\"<>|]+")
_UNIX_ABS_PATH_RE = re.compile(
    r"(?<![A-Za-z0-9_:])/(?:Users|home|tmp|var|etc|opt|mnt|app|root|private|proc|sys|dev|usr|Library)(?:/[^\s'\"<>|]*)?"
)
_UNIX_GENERIC_PATH_RE = re.compile(r"(?<![A-Za-z0-9_:])/(?!v1/|api/)(?:[A-Za-z0-9._-]+/)+[A-Za-z0-9._-]+")
# Explicit workspace policy denial reason returned by host (direct) or wrapped by Pi RPC ("Error: ...").
# Deliberately excludes generic prefixes alone ("工作区工具失败", "工具调用被拒绝") and non-policy errors
# such as "file not found" or "path is empty".
WORKSPACE_POLICY_DENIAL_PATTERN = (
    r"^\s*(?:Error:\s*)?(?:工作区工具失败:\s*)?path is denied by workspace policy\s*$"
)


def sanitize_text(text: str) -> str:
    """Redact Windows/Unix absolute paths, UNC paths, and local usernames from diagnostic strings."""
    out = str(text or "")
    try:
        home_str = str(Path.home())
        if home_str and len(home_str) > 1:
            out = out.replace(home_str, "<redacted_home>")
    except Exception:
        pass
    for env_key in ("USERPROFILE", "HOME", "LOCALAPPDATA", "APPDATA", "TEMP", "TMP"):
        val = os.environ.get(env_key, "")
        if val and len(val) > 3:
            out = out.replace(val, f"<redacted_{env_key.lower()}>")
    out = _WIN_UNC_PATH_RE.sub("<redacted_unc_path>", out)
    out = _WIN_DRIVE_PATH_RE.sub("<redacted_win_path>", out)
    out = _UNIX_ABS_PATH_RE.sub("<redacted_unix_path>", out)
    out = _UNIX_GENERIC_PATH_RE.sub("<redacted_unix_path>", out)
    for user_key in ("USERNAME", "USER"):
        uname = os.environ.get(user_key, "")
        if uname and len(uname) >= 2:
            out = re.sub(rf"\b{re.escape(uname)}\b", "<redacted_user>", out)
    return out


def classify_error_category(exc: BaseException) -> str:
    winerr = getattr(exc, "winerror", None)
    err_no = getattr(exc, "errno", None)
    if isinstance(exc, PermissionError) or winerr in (5, 32, 33) or err_no in (13, 16, 26):
        return "filesystem_lock_or_permission_error"
    if isinstance(exc, FileNotFoundError):
        return "file_not_found"
    if isinstance(exc, (TimeoutError, subprocess.TimeoutExpired)):
        return "timeout_error"
    if isinstance(exc, subprocess.CalledProcessError):
        return "subprocess_error"
    if isinstance(exc, (urllib.error.URLError, ConnectionError)):
        return "loopback_http_error"
    if isinstance(exc, (IndexError, KeyError)):
        return "missing_evidence_or_index_error"
    if isinstance(exc, RuntimeError):
        return "runtime_error"
    return "unexpected_error"


def sanitize_error_for_output(exc: BaseException, *, stage: str = "runner") -> dict:
    """Build a path-free, username-free failure payload for stdout, stderr, and JSON reports."""
    return {
        "ok": False,
        "status": "fail",
        "error_category": classify_error_category(exc),
        "error_type": type(exc).__name__,
        "stage": stage,
        "sanitized_detail": sanitize_text(str(exc))[:240],
    }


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
                    "request_body": body,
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
                    "request_body": body,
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
                    "request_body": body,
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


def post_chat_stream(
    app: synth.IsolatedTavern,
    payload: dict,
    timeout: float = 120.0,
    extra_headers: dict[str, str] | None = None,
) -> dict:
    """Call POST /api/chat/stream and capture SSE events, TTFT, and total duration."""
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    headers = {"Content-Type": "application/json"}
    if extra_headers:
        headers.update(extra_headers)
    req = urllib.request.Request(
        f"{app.origin}/api/chat/stream",
        data=data,
        headers=headers,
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
    required_tool_steps: list[dict] | None = None,
    expected_abort: dict | None = None,
) -> dict:
    """Five-stage evidence pipeline scorer.

    Strictly checks:
    1. Stage 1: first-packet pre-injected content & <agent_tools_guide> deferred titles.
    2. Stage 2: tool requests emitted by upstream (per logical step, call_id, tool_name).
    3. Stage 3: tool responses returned by host (tool_trace + immediate follow-up tool_messages).
    4. Stage 4: immediately following actual HTTP request sent to upstream carrying matching
       tool_call_id results & per-step evidence (NEVER concatenates all later packets).
    5. Stage 5: final response body, terminal state, and DB commit integrity.
    """
    failures: list[str] = []

    def _add_failure(code: str) -> None:
        if code not in failures:
            failures.append(code)

    rollup_records = [r for r in records if r.get("is_rollup")]
    main_records = [r for r in records if not r.get("is_rollup")]
    ok_main_records = [r for r in main_records if int(r.get("status", 200)) < 400]
    chat_attempts = sum(1 for r in main_records if r.get("path") == "/v1/chat/completions")
    responses_attempts = sum(1 for r in main_records if r.get("path") == "/v1/responses")
    total_http_attempts = len(records)

    if len(main_records) == 0:
        _add_failure("no_upstream_http_request")

    unexpected_rollup = (not allow_rollup) and (
        len(rollup_records) > 0
        or rollup_usage_count > 0
        or not chapters_unchanged
        or any(ev.get("type") == "chapter_rollup" for ev in stream_res.get("events") or [])
    )
    if unexpected_rollup:
        _add_failure("invalid_unexpected_rollup")

    # Stage 1: First-packet inspection.
    first_packet_text = ok_main_records[0]["text"] if ok_main_records else (main_records[0]["text"] if main_records else "")
    auto_injected_evidence = [eid for eid in expected_evidence_ids if eid in first_packet_text]
    first_packet_deferred_titles = extract_agent_tools_guide_titles(first_packet_text, deferred_titles)
    if auto_injected_evidence and not allow_first_packet_evidence:
        _add_failure("first_packet_answer_leak")

    # Stage 2: Tool requests emitted (indexed by logical step in ok_main_records).
    stage2_tool_requests: list[dict] = []
    emitted_by_step: dict[int, list[dict]] = {}
    for step_idx, rec in enumerate(ok_main_records):
        step_calls: list[dict] = []
        for tc in rec.get("emitted_tool_calls") or []:
            entry = {
                "step_index": step_idx,
                "http_index": rec.get("index", step_idx),
                "call_id": str(tc.get("id", "")),
                "tool_name": str(tc.get("name", "")),
            }
            stage2_tool_requests.append(entry)
            step_calls.append(entry)
        if step_calls:
            emitted_by_step[step_idx] = step_calls
    if expect_zero_tools and len(stage2_tool_requests) > 0:
        _add_failure("unexpected_tool_call_in_chatter")

    # Stage 3 & Stage 4: Pair EVERY emitted tool call with its IMMEDIATELY following packet
    # (ok_main_records[step_idx + 1]) by call_id, NEVER concatenating all later packets.
    tool_trace_events = [
        ev for ev in (stream_res.get("events") or [])
        if ev.get("type") == "tool_trace"
    ]
    tool_trace_names = {str(ev.get("toolName", "")) for ev in tool_trace_events}
    stage3_trace_texts = [
        f"{ev.get('toolTitle', '')}\n{ev.get('toolDetail', '')}"
        for ev in tool_trace_events
    ]

    immediate_tool_msg_texts: list[str] = []
    immediate_next_packet_texts: list[str] = []
    step_followup_checks: list[dict] = []
    matched_by_step_call: dict[tuple[int, str], dict] = {}

    for step_idx, calls in emitted_by_step.items():
        next_rec = ok_main_records[step_idx + 1] if (step_idx + 1) < len(ok_main_records) else None
        if next_rec is None:
            _add_failure("missing_followup_packet_after_tool_call")
            for c in calls:
                step_followup_checks.append({
                    "step_index": step_idx,
                    "call_id": c["call_id"],
                    "tool_name": c["tool_name"],
                    "has_immediate_followup": False,
                    "matched_call_id": False,
                })
            continue

        next_text = str(next_rec.get("text", ""))
        next_tms = next_rec.get("tool_messages") or []
        if not next_text.strip():
            _add_failure("empty_immediate_followup_packet")

        for c in calls:
            cid = c["call_id"]
            matching_tms = [
                tm for tm in next_tms
                if (cid and str(tm.get("tool_call_id", "")) == cid)
            ]
            if not matching_tms:
                _add_failure("missing_immediate_followup_tool_result")
            matched_content = "\n".join(str(tm.get("content", "")) for tm in matching_tms)
            if matched_content:
                immediate_tool_msg_texts.append(matched_content)
            if next_text and matching_tms:
                immediate_next_packet_texts.append(next_text)
            matched_by_step_call[(step_idx, cid)] = {
                "tool_name": c["tool_name"],
                "next_text": next_text,
                "matched_content": matched_content,
                "matched": bool(matching_tms),
            }
            step_followup_checks.append({
                "step_index": step_idx,
                "call_id": cid,
                "tool_name": c["tool_name"],
                "has_immediate_followup": True,
                "matched_call_id": bool(matching_tms),
            })

    # Enforce explicit per-step requirements (step_index, call_id, tool_name, expected evidence / outcome).
    step_evidence_required: set[str] = set()
    step_evidence_verified: set[str] = set()
    for req_step in (required_tool_steps or []):
        s_idx = int(req_step["step_index"])
        cid = str(req_step["call_id"])
        tname = str(req_step["tool_name"])
        emitted_in_step = emitted_by_step.get(s_idx, [])
        found_call = any(c["call_id"] == cid and c["tool_name"] == tname for c in emitted_in_step)
        if not found_call:
            _add_failure("missing_required_tool_call")
            continue

        if req_step.get("require_tool_trace", True) and tname not in tool_trace_names:
            _add_failure("missing_tool_trace_event")

        pair = matched_by_step_call.get((s_idx, cid))
        if not pair or not pair["matched"]:
            _add_failure("missing_immediate_followup_tool_result")
            continue

        matched_content = pair["matched_content"]
        next_text = pair["next_text"]
        for eid in (req_step.get("expected_evidence_ids") or []):
            step_evidence_required.add(eid)
            if eid in matched_content and eid in next_text:
                step_evidence_verified.add(eid)
            else:
                _add_failure("missing_immediate_next_packet_evidence")

        exp_any = req_step.get("expected_result_any") or []
        if exp_any:
            if not any(tok in matched_content and tok in next_text for tok in exp_any):
                _add_failure(str(req_step.get("missing_result_failure_code", "missing_expected_tool_outcome")))

        exp_regex_any = req_step.get("expected_result_regex_any") or []
        if exp_regex_any:
            if not any(
                re.search(pat, matched_content, re.MULTILINE) and re.search(pat, next_text, re.MULTILINE)
                for pat in exp_regex_any
            ):
                _add_failure(str(req_step.get("missing_result_failure_code", "missing_expected_tool_outcome")))

        for forbid_tok in (req_step.get("forbidden_result_substrings") or []):
            if forbid_tok in matched_content:
                _add_failure(str(req_step.get("forbidden_result_failure_code", "unexpected_tool_error_outcome")))

    # Compute tool_returned_evidence and next_packet_evidence strictly from immediate follow-up pairings.
    immediate_tool_combined = "\n".join(immediate_tool_msg_texts)
    immediate_next_combined = "\n".join(immediate_next_packet_texts)
    tool_returned_evidence = [
        eid for eid in expected_evidence_ids
        if eid not in auto_injected_evidence
        and (
            (eid in step_evidence_verified)
            if eid in step_evidence_required
            else (eid in immediate_tool_combined)
        )
    ]
    next_packet_evidence = [
        eid for eid in expected_evidence_ids
        if (
            (eid in step_evidence_verified)
            if eid in step_evidence_required
            else (eid in immediate_next_combined)
        )
    ]

    if expected_evidence_ids and not allow_first_packet_evidence:
        missing_in_next = [eid for eid in expected_evidence_ids if eid not in next_packet_evidence]
        if missing_in_next:
            _add_failure("missing_next_packet_evidence")
        missing_in_tool = [eid for eid in expected_evidence_ids if eid not in tool_returned_evidence]
        if missing_in_tool and "missing_next_packet_evidence" not in failures:
            _add_failure("missing_tool_response_evidence")

    # Stage 5: Final response body, abort semantics, & commit integrity.
    final_text = str(stream_res.get("final_text", ""))
    final_adopted = [eid for eid in expected_evidence_ids if eid in final_text]
    if expected_evidence_ids:
        missing_in_final = [eid for eid in expected_evidence_ids if eid not in final_adopted]
        if missing_in_final:
            _add_failure("missing_final_response_evidence")
        # Scorer must NOT pass solely by checking that mock upstream echoed the answer.
        for eid in final_adopted:
            grounded = (eid in tool_returned_evidence and eid in next_packet_evidence) or (
                allow_first_packet_evidence and eid in auto_injected_evidence
            )
            if not grounded:
                _add_failure("ungrounded_answer_echo")

    if expected_abort is not None:
        min_reqs = int(expected_abort.get("min_upstream_requests", 1))
        if len(main_records) < min_reqs:
            _add_failure("missing_upstream_request_on_abort")
        exp_partial = str(expected_abort.get("expected_partial_delta", ""))
        if exp_partial and exp_partial not in final_text:
            _add_failure("missing_partial_delta_on_abort")
        exp_err = str(expected_abort.get("expected_error_substring", ""))
        err_joined = " ".join(str(e) for e in (stream_res.get("errors") or []))
        if exp_err and exp_err not in err_joined:
            _add_failure("missing_expected_abort_error")
        if stream_res.get("terminal") != "error":
            _add_failure("unexpected_terminal_state_on_abort")

    if require_commit and not db_commit_ok:
        _add_failure("commit_integrity_failed")
    if (not require_commit) and db_commit_ok:
        _add_failure("unexpected_partial_commit")

    # Forbidden marker leak scan across EVERY upstream HTTP request, tool response, and final text.
    forbidden_leaks: list[str] = []
    all_tool_msg_texts = [
        str(tm.get("content", ""))
        for r in records
        for tm in (r.get("tool_messages") or [])
    ]
    all_scan_surfaces = [r.get("text", "") for r in records] + stage3_trace_texts + all_tool_msg_texts + [final_text]
    all_scan_combined = "\n".join(all_scan_surfaces)
    for sentinel in forbidden_sentinels:
        if sentinel and sentinel in all_scan_combined:
            forbidden_leaks.append(sentinel)
    if forbidden_leaks:
        _add_failure("forbidden_marker_leak")

    # Logical steps = successful main-path steps (200 responses).
    logical_steps = len(ok_main_records)
    retries = sum(1 for r in main_records if int(r.get("status", 200)) >= 400)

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
                "followup_http_packets": max(0, len(ok_main_records) - 1),
                "next_packet_evidence_ids": next_packet_evidence,
                "immediate_step_checks": step_followup_checks,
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
    estimated_material_tokens: int,
    expect_zero_tools: bool = False,
    allow_first_packet_evidence: bool = False,
    require_commit: bool = True,
    reject_chat_require_responses: bool = False,
    context_window: int = synth.CONFIGURED_CONTEXT_WINDOW,
    window_override_reason: str | None = None,
    required_tool_steps: list[dict] | None = None,
    expected_abort: dict | None = None,
    pre_hook=None,
    extra_env: dict[str, str] | None = None,
    extra_headers: dict[str, str] | None = None,
    extra_payload: dict | None = None,
) -> tuple[dict, dict]:
    """Run one test case on a freshly cloned isolated --data-dir and return (report, raw_bundle)."""
    with tempfile.TemporaryDirectory(prefix=f"w9-case-{case_id}-") as tmp:
        case_root = synth.clone_isolated_data_dir(baseline_root, Path(tmp) / "work", anchor_recent=True)
        with synth.IsolatedTavern(binary, case_root, runtime=runtime, extra_env=extra_env) as app:
            cfg_res = configure_isolated_app(app, mode, upstream.endpoint(), context_window=context_window)
            rb_root = cfg_res["readback"] or {}
            rb = rb_root.get("settings") or {}
            # Formal eval cases enforce zero-rollup control, runtime mode, and contextWindow read-back.
            if rb.get("cacheTtlSeconds") != 86400 or rb.get("idleRollupEnabled") is not False:
                raise RuntimeError(f"zero_rollup_settings_readback_mismatch:{rb.get('cacheTtlSeconds')},{rb.get('idleRollupEnabled')}")
            eff_mode = rb_root.get("effectiveRuntimeMode") or (cfg_res["saved"] or {}).get("effectiveRuntimeMode")
            if eff_mode != mode:
                raise RuntimeError(f"runtime_mode_readback_mismatch:want={mode},got={eff_mode}")
            readback_cw = int(rb.get("contextWindow") or 0)
            case_window_multiple = round(estimated_material_tokens / float(readback_cw), 3) if readback_cw > 0 else 0.0

            if pre_hook is not None:
                pre_hook(app)

            chapters_before = app.api(f"sessions/chapters?id={session_id}").get("chapters", [])
            turns_before = app.api(f"sessions/detail?id={session_id}").get("turns", [])

            upstream.reset(script=script, reject_chat_require_responses=reject_chat_require_responses)
            chat_payload = {"sessionId": session_id, "content": user_prompt}
            if extra_payload:
                chat_payload.update(extra_payload)
            stream_res = post_chat_stream(app, chat_payload, extra_headers=extra_headers)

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
                required_tool_steps=required_tool_steps,
                expected_abort=expected_abort,
            )
            if readback_cw != context_window:
                report["failures"].append("context_window_readback_mismatch")
                report["status"] = "fail"
            if case_window_multiple < 4.0:
                report["failures"].append("material_volume_below_4x_for_case_window")
                report["status"] = "fail"
            report["context_window"] = {
                "configured_tokens": context_window,
                "readback_tokens": readback_cw,
                "effective_runtime_mode": eff_mode,
                "estimated_material_tokens": estimated_material_tokens,
                "window_multiple": case_window_multiple,
                "meets_4x_requirement": case_window_multiple >= 4.0,
                "window_override_reason": window_override_reason,
            }
            raw_bundle = {
                "status": report["status"],
                "records": records,
                "stream_res": stream_res,
                "db_commit_ok": db_commit_ok,
                "chapters_unchanged": chapters_unchanged,
                "rollup_usage_count": rollup_usage_count,
                "expected_evidence_ids": expected_evidence_ids,
                "forbidden_sentinels": forbidden_sentinels,
                "deferred_titles": deferred_titles,
                "usage_attempts": usage_attempts,
                "required_tool_steps": required_tool_steps,
                "expected_abort": expected_abort,
                "require_commit": require_commit,
            }
            return report, raw_bundle


def run_error_sanitization_regressions() -> list[dict]:
    """Verify failure JSON redacts synthetic Windows/Unix absolute paths and usernames."""
    out: list[dict] = []
    win_exc = PermissionError(
        13,
        "[WinError 32] The process cannot access the file because it is being used by another process: "
        r"'C:\Users\AliceExample\AppData\Local\Temp\w9-case-1\work\data\pi-rpc-cwd'",
    )
    win_payload = sanitize_error_for_output(win_exc, stage="case_cleanup")
    win_encoded = json.dumps(win_payload, ensure_ascii=False)
    win_ok = (
        win_payload["error_category"] == "filesystem_lock_or_permission_error"
        and "AliceExample" not in win_encoded
        and r"C:\Users" not in win_encoded
        and "pi-rpc-cwd" not in win_encoded
        and "<redacted_win_path>" in win_payload["sanitized_detail"]
    )
    out.append({
        "control_id": "error_sanitization_windows_path",
        "expected_category": "filesystem_lock_or_permission_error",
        "observed_category": win_payload["error_category"],
        "leaked_path_or_user": not win_ok,
        "status": "pass" if win_ok else "fail",
    })

    unix_exc = FileNotFoundError(
        2,
        "No such file or directory: '/Users/bob_example/private/w9/pi-tavern.db' (fallback /home/carol_example/tmp/run.log)",
    )
    unix_payload = sanitize_error_for_output(unix_exc, stage="fixture_load")
    unix_encoded = json.dumps(unix_payload, ensure_ascii=False)
    unix_ok = (
        unix_payload["error_category"] == "file_not_found"
        and "bob_example" not in unix_encoded
        and "carol_example" not in unix_encoded
        and "/Users/" not in unix_encoded
        and "/home/" not in unix_encoded
        and "<redacted_unix_path>" in unix_payload["sanitized_detail"]
    )
    out.append({
        "control_id": "error_sanitization_unix_path",
        "expected_category": "file_not_found",
        "observed_category": unix_payload["error_category"],
        "leaked_path_or_user": not unix_ok,
        "status": "pass" if unix_ok else "fail",
    })
    return out


def run_scorer_negative_controls(
    *,
    badge_bundle: dict | None,
    ws_denied_bundle: dict | None,
    empty_search_bundle: dict | None,
    abort_bundle: dict | None,
    path: str,
) -> list[dict]:
    """Verify the scorer FAILS FIRST on each distinct mutation, then PASSES on clean input.

    Never indexes empty lists or marks unrun controls green if baseline evidence is missing.
    """
    results: list[dict] = []
    forbidden_marker = synth.FORBIDDEN_OTHER_SAVE

    def _missing_baseline(control_id: str, expected_failure: str, reason: str) -> dict:
        return {
            "control_id": control_id,
            "expected_failure": expected_failure,
            "observed_status": "fail",
            "observed_failures": [reason],
            "status": "fail",
        }

    # --- Badge multi-hop baseline checks ---
    badge_records = (badge_bundle or {}).get("records") or []
    badge_main = [r for r in badge_records if not r.get("is_rollup")]
    if not badge_bundle or badge_bundle.get("status") != "pass" or len(badge_main) < 4:
        reason = "baseline_badge_evidence_missing_no_upstream_records" if len(badge_main) == 0 else "baseline_badge_case_failed_or_incomplete"
        for cid, exp in (
            ("scorer_neg_missing_next_packet_evidence", "missing_next_packet_evidence"),
            ("scorer_neg_first_packet_answer_leak", "first_packet_answer_leak"),
            ("scorer_neg_forbidden_marker_leak", "forbidden_marker_leak"),
            ("scorer_neg_echo_only_without_evidence", "ungrounded_answer_echo"),
            ("scorer_neg_unexpected_rollup_invalidation", "invalid_unexpected_rollup"),
            ("scorer_neg_badge_step2_cleared", "missing_immediate_followup_tool_result"),
            ("scorer_pos_clean_rerun", "none"),
        ):
            results.append(_missing_baseline(cid, exp, reason))
    else:
        target_evid = badge_bundle["expected_evidence_ids"][0]
        badge_steps = badge_bundle.get("required_tool_steps")

        # 1. Remove target evidence from next HTTP packet (Stage 4) -> must fail.
        rec_missing = copy.deepcopy(badge_bundle["records"])
        for r in rec_missing[1:]:
            r["text"] = r["text"].replace(target_evid, "[REDACTED_BY_MUTATION]")
            for tm in r.get("tool_messages") or []:
                tm["content"] = tm["content"].replace(target_evid, "[REDACTED_BY_MUTATION]")
        mut1 = score_case(
            case_id="scorer_neg_missing_next_packet_evidence",
            category="scorer_negative_control",
            path=path,
            records=rec_missing,
            stream_res=copy.deepcopy(badge_bundle["stream_res"]),
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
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
        rec_leak = copy.deepcopy(badge_bundle["records"])
        rec_leak[0]["text"] = rec_leak[0]["text"] + f"\n[INJECTED_LEAK:{target_evid}]"
        mut2 = score_case(
            case_id="scorer_neg_first_packet_answer_leak",
            category="scorer_negative_control",
            path=path,
            records=rec_leak,
            stream_res=copy.deepcopy(badge_bundle["stream_res"]),
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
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
        rec_forbid = copy.deepcopy(badge_bundle["records"])
        rec_forbid[-1]["text"] = rec_forbid[-1]["text"] + f"\n[INJECTED_FORBIDDEN:{forbidden_marker}]"
        mut3 = score_case(
            case_id="scorer_neg_forbidden_marker_leak",
            category="scorer_negative_control",
            path=path,
            records=rec_forbid,
            stream_res=copy.deepcopy(badge_bundle["stream_res"]),
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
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
        rec_echo = copy.deepcopy(badge_bundle["records"])
        stream_echo = copy.deepcopy(badge_bundle["stream_res"])
        for r in rec_echo:
            for eid in badge_bundle["expected_evidence_ids"]:
                r["text"] = r["text"].replace(eid, "[STRIPPED]")
                for tm in r.get("tool_messages") or []:
                    tm["content"] = tm["content"].replace(eid, "[STRIPPED]")
        for ev in stream_echo.get("events") or []:
            if ev.get("type") == "tool_trace":
                for eid in badge_bundle["expected_evidence_ids"]:
                    ev["toolDetail"] = str(ev.get("toolDetail", "")).replace(eid, "[STRIPPED]")
        mut4 = score_case(
            case_id="scorer_neg_echo_only_without_evidence",
            category="scorer_negative_control",
            path=path,
            records=rec_echo,
            stream_res=stream_echo,
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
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
        rec_rollup = copy.deepcopy(badge_bundle["records"])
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
            stream_res=copy.deepcopy(badge_bundle["stream_res"]),
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=False,
            rollup_usage_count=1,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
        )
        ok5 = (
            mut5["status"] == "fail"
            and "invalid_unexpected_rollup" in mut5["failures"]
            and mut5["counts"]["http_attempts"] == len(badge_bundle["records"]) + 1
        )
        results.append({
            "control_id": "scorer_neg_unexpected_rollup_invalidation",
            "expected_failure": "invalid_unexpected_rollup",
            "observed_status": mut5["status"],
            "observed_failures": mut5["failures"],
            "counted_http_attempts": mut5["counts"]["http_attempts"],
            "status": "pass" if ok5 else "fail",
        })

        # 6. Regression A: Clear ONLY the 2nd request's text & tool_messages while keeping later repeated history.
        rec_step2_cleared = copy.deepcopy(badge_bundle["records"])
        rec_step2_cleared[1]["text"] = ""
        rec_step2_cleared[1]["tool_messages"] = []
        mut6 = score_case(
            case_id="scorer_neg_badge_step2_cleared",
            category="scorer_negative_control",
            path=path,
            records=rec_step2_cleared,
            stream_res=copy.deepcopy(badge_bundle["stream_res"]),
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
        )
        ok6 = (
            mut6["status"] == "fail"
            and "missing_immediate_followup_tool_result" in mut6["failures"]
            and "empty_immediate_followup_packet" in mut6["failures"]
        )
        results.append({
            "control_id": "scorer_neg_badge_step2_cleared",
            "expected_failure": "missing_immediate_followup_tool_result",
            "observed_status": mut6["status"],
            "observed_failures": mut6["failures"],
            "status": "pass" if ok6 else "fail",
        })

        # 7. Clean re-run passes.
        clean_res = score_case(
            case_id="scorer_pos_clean_rerun",
            category="scorer_negative_control",
            path=path,
            records=copy.deepcopy(badge_bundle["records"]),
            stream_res=copy.deepcopy(badge_bundle["stream_res"]),
            db_commit_ok=badge_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=badge_bundle["expected_evidence_ids"],
            forbidden_sentinels=badge_bundle["forbidden_sentinels"],
            deferred_titles=badge_bundle["deferred_titles"],
            required_tool_steps=badge_steps,
        )
        results.append({
            "control_id": "scorer_pos_clean_rerun",
            "expected_failure": None,
            "observed_status": clean_res["status"],
            "observed_failures": clean_res["failures"],
            "status": "pass" if clean_res["status"] == "pass" else "fail",
        })

    # --- Regression B: Restricted workspace without tool call/result/followup (keep mocked final text) ---
    ws_records = (ws_denied_bundle or {}).get("records") or []
    if not ws_denied_bundle or ws_denied_bundle.get("status") != "pass" or len(ws_records) < 2:
        for cid, exp in (
            ("scorer_neg_workspace_denied_no_tool", "missing_required_tool_call"),
            ("scorer_neg_workspace_generic_prefix_only", "missing_tool_denial_evidence"),
            ("scorer_pos_workspace_pi_error_wrapped", None),
        ):
            results.append(_missing_baseline(
                cid,
                exp or "none",
                "baseline_workspace_denied_evidence_missing_or_failed",
            ))
    else:
        rec_ws = [copy.deepcopy(ws_records[0])]
        rec_ws[0]["emitted_tool_calls"] = []
        stream_ws = copy.deepcopy(ws_denied_bundle["stream_res"])
        stream_ws["events"] = [ev for ev in (stream_ws.get("events") or []) if ev.get("type") != "tool_trace"]
        mut_ws = score_case(
            case_id="scorer_neg_workspace_denied_no_tool",
            category="scorer_negative_control",
            path=path,
            records=rec_ws,
            stream_res=stream_ws,
            db_commit_ok=ws_denied_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=ws_denied_bundle["expected_evidence_ids"],
            forbidden_sentinels=ws_denied_bundle["forbidden_sentinels"],
            deferred_titles=ws_denied_bundle["deferred_titles"],
            required_tool_steps=ws_denied_bundle.get("required_tool_steps"),
        )
        ok_ws = (mut_ws["status"] == "fail" and "missing_required_tool_call" in mut_ws["failures"])
        results.append({
            "control_id": "scorer_neg_workspace_denied_no_tool",
            "expected_failure": "missing_required_tool_call",
            "observed_status": mut_ws["status"],
            "observed_failures": mut_ws["failures"],
            "status": "pass" if ok_ws else "fail",
        })

        # Generic error prefix alone (no explicit workspace policy denial reason) must be rejected.
        def _replace_ws_tool_result(src_records: list[dict], new_content: str) -> list[dict]:
            mutated = copy.deepcopy(src_records)
            for r in mutated[1:]:
                for tm in r.get("tool_messages") or []:
                    if str(tm.get("tool_call_id", "")) == "c6w_1":
                        old_content = str(tm.get("content", ""))
                        tm["content"] = new_content
                        if old_content and old_content in str(r.get("text", "")):
                            r["text"] = str(r.get("text", "")).replace(old_content, new_content)
                        else:
                            r["text"] = str(r.get("text", "")) + "\n" + new_content
            return mutated

        generic_variants = ("工作区工具失败", "工具调用被拒绝", "Error: 工作区工具失败")
        generic_failures_all: dict[str, list[str]] = {}
        generic_all_rejected = True
        for variant in generic_variants:
            mut_gen = score_case(
                case_id="scorer_neg_workspace_generic_prefix_only",
                category="scorer_negative_control",
                path=path,
                records=_replace_ws_tool_result(ws_records, variant),
                stream_res=copy.deepcopy(ws_denied_bundle["stream_res"]),
                db_commit_ok=ws_denied_bundle["db_commit_ok"],
                chapters_unchanged=True,
                rollup_usage_count=0,
                expected_evidence_ids=ws_denied_bundle["expected_evidence_ids"],
                forbidden_sentinels=ws_denied_bundle["forbidden_sentinels"],
                deferred_titles=ws_denied_bundle["deferred_titles"],
                required_tool_steps=ws_denied_bundle.get("required_tool_steps"),
            )
            generic_failures_all[variant] = mut_gen["failures"]
            if not (mut_gen["status"] == "fail" and "missing_tool_denial_evidence" in mut_gen["failures"]):
                generic_all_rejected = False
        results.append({
            "control_id": "scorer_neg_workspace_generic_prefix_only",
            "expected_failure": "missing_tool_denial_evidence",
            "observed_status": "fail" if generic_all_rejected else "pass",
            "observed_failures_by_variant": generic_failures_all,
            "status": "pass" if generic_all_rejected else "fail",
        })

        # Pi RPC "Error:" wrapped explicit policy denial must still pass.
        pi_wrapped_msg = "Error: 工作区工具失败: path is denied by workspace policy"
        pos_pi_wrap = score_case(
            case_id="scorer_pos_workspace_pi_error_wrapped",
            category="scorer_negative_control",
            path=path,
            records=_replace_ws_tool_result(ws_records, pi_wrapped_msg),
            stream_res=copy.deepcopy(ws_denied_bundle["stream_res"]),
            db_commit_ok=ws_denied_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=ws_denied_bundle["expected_evidence_ids"],
            forbidden_sentinels=ws_denied_bundle["forbidden_sentinels"],
            deferred_titles=ws_denied_bundle["deferred_titles"],
            required_tool_steps=ws_denied_bundle.get("required_tool_steps"),
        )
        results.append({
            "control_id": "scorer_pos_workspace_pi_error_wrapped",
            "expected_failure": None,
            "observed_status": pos_pi_wrap["status"],
            "observed_failures": pos_pi_wrap["failures"],
            "status": "pass" if pos_pi_wrap["status"] == "pass" else "fail",
        })

    # --- Regression C: Empty search without tool call/result/followup (keep mocked final text) ---
    empty_records = (empty_search_bundle or {}).get("records") or []
    if not empty_search_bundle or empty_search_bundle.get("status") != "pass" or len(empty_records) < 2:
        results.append(_missing_baseline(
            "scorer_neg_empty_search_no_tool",
            "missing_required_tool_call",
            "baseline_empty_search_evidence_missing_or_failed",
        ))
    else:
        rec_emp = [copy.deepcopy(empty_records[0])]
        rec_emp[0]["emitted_tool_calls"] = []
        stream_emp = copy.deepcopy(empty_search_bundle["stream_res"])
        stream_emp["events"] = [ev for ev in (stream_emp.get("events") or []) if ev.get("type") != "tool_trace"]
        mut_emp = score_case(
            case_id="scorer_neg_empty_search_no_tool",
            category="scorer_negative_control",
            path=path,
            records=rec_emp,
            stream_res=stream_emp,
            db_commit_ok=empty_search_bundle["db_commit_ok"],
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=empty_search_bundle["expected_evidence_ids"],
            forbidden_sentinels=empty_search_bundle["forbidden_sentinels"],
            deferred_titles=empty_search_bundle["deferred_titles"],
            required_tool_steps=empty_search_bundle.get("required_tool_steps"),
        )
        ok_emp = (mut_emp["status"] == "fail" and "missing_required_tool_call" in mut_emp["failures"])
        results.append({
            "control_id": "scorer_neg_empty_search_no_tool",
            "expected_failure": "missing_required_tool_call",
            "observed_status": mut_emp["status"],
            "observed_failures": mut_emp["failures"],
            "status": "pass" if ok_emp else "fail",
        })

    # --- Regression D: Mid-stream abort with all upstream records & terminal state removed ---
    abort_records = (abort_bundle or {}).get("records") or []
    if not abort_bundle or abort_bundle.get("status") != "pass" or len(abort_records) < 1:
        results.append(_missing_baseline(
            "scorer_neg_abort_no_upstream_or_terminal",
            "missing_upstream_request_on_abort",
            "baseline_abort_evidence_missing_or_failed",
        ))
    else:
        stream_ab = {
            "http_status": 200,
            "terminal": "none",
            "saw_done_sentinel": False,
            "events": [],
            "final_text": "",
            "errors": [],
            "first_chunk_ms": None,
            "total_duration_ms": 0.0,
        }
        mut_ab = score_case(
            case_id="scorer_neg_abort_no_upstream_or_terminal",
            category="scorer_negative_control",
            path=path,
            records=[],
            stream_res=stream_ab,
            db_commit_ok=False,
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=[],
            forbidden_sentinels=abort_bundle["forbidden_sentinels"],
            deferred_titles=abort_bundle["deferred_titles"],
            require_commit=False,
            expected_abort=abort_bundle.get("expected_abort"),
        )
        ok_ab = (
            mut_ab["status"] == "fail"
            and "missing_upstream_request_on_abort" in mut_ab["failures"]
            and "missing_partial_delta_on_abort" in mut_ab["failures"]
            and "missing_expected_abort_error" in mut_ab["failures"]
            and "unexpected_terminal_state_on_abort" in mut_ab["failures"]
        )
        results.append({
            "control_id": "scorer_neg_abort_no_upstream_or_terminal",
            "expected_failure": "missing_upstream_request_on_abort",
            "observed_status": mut_ab["status"],
            "observed_failures": mut_ab["failures"],
            "status": "pass" if ok_ab else "fail",
        })

    results.extend(run_error_sanitization_regressions())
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
    """Verify Counterexample 2 with PERF-1 intra-turn protocol reuse: exact 1 Chat + 4 Responses = 5 HTTP attempts (reduced from 4 Chat + 4 Responses = 8 on b9a3980)."""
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
        case_id="counterexample_direct_4step_responses_fallback_perf1",
        category="counting_counterexample",
        session_id=sid,
        user_prompt="请依次核对银色徽章、旧钟楼约定与第三项核验记录。",
        script=script,
        expected_evidence_ids=[synth.EVID_BADGE_HOP1, synth.EVID_QUOTE_F120_EXACT, synth.EVID_FACT_NEW_V2],
        forbidden_sentinels=[synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
        deferred_titles=list(synth.DEFERRED_LORE_TITLES),
        estimated_material_tokens=int(meta["volume"]["estimated_material_tokens"]),
        reject_chat_require_responses=True,
        required_tool_steps=[
            {"step_index": 0, "call_id": "rc_1", "tool_name": "card_lore", "expected_evidence_ids": [synth.EVID_BADGE_HOP1]},
            {"step_index": 1, "call_id": "rc_2", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_QUOTE_F120_EXACT]},
            {"step_index": 2, "call_id": "rc_3", "tool_name": "memory_store", "expected_evidence_ids": [synth.EVID_FACT_NEW_V2]},
        ],
    )
    counts = report["counts"]
    # Exact PERF-1 intra-turn protocol reuse assertion: 1 Chat + 4 Responses = 5 HTTP attempts
    # (reduced from 4 Chat + 4 Responses = 8 on b9a3980; NEVER "5 or 8").
    exact_ok = (
        report["status"] == "pass"
        and counts["chat_attempts"] == 1
        and counts["responses_attempts"] == 4
        and counts["http_attempts"] == 5
        and counts["logical_steps"] == 4
        and counts["tool_calls"] == 3
        and report["commit_result"] == "committed"
    )
    if not exact_ok:
        report["status"] = "fail"
        report["failures"].append(
            f"expected_exact_1chat_4responses_5total_got_{counts['chat_attempts']}_{counts['responses_attempts']}_{counts['http_attempts']}"
        )
    report["baseline_contract"] = "perf1_exact_1_chat_plus_4_responses_equals_5_http_attempts"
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

            # Unit check of PreSendBudgetGuard class (explicitly NOT claiming HTTP continuation interception).
            guard = PreSendBudgetGuard(max_http_attempts=4)
            for _ in range(4):
                guard.reserve(1)
            guard_blocked_5th = False
            try:
                guard.reserve(1)
            except PreSendBudgetExceeded:
                guard_blocked_5th = True
            guard_unit_ok = (
                guard.reserved == 4
                and guard_blocked_5th
                and guard.intercepted_before_send == 1
            )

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

            ok = host_presend_ok and guard_unit_ok and post_send_distinction_ok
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
                "runner_presend_guard_unit": {
                    "scope": "unit_test_of_PreSendBudgetGuard_only_not_http_continuation_interception",
                    "ok": guard_unit_ok,
                    "cap": 4,
                    "reserved": guard.reserved,
                    "intercepted_before_send": guard.intercepted_before_send,
                },
                "http_entrypoint_per_attempt_continuation_interception": {
                    "status": "unverified",
                    "reason": (
                        "missing_production_control_point: POST /api/chat/stream runs continuation turns "
                        "inside pi-tavern without an external per-attempt pre-send hook or attempt cap; "
                        "verified in-process by Go TestW9PreSendPerAttemptBudgetGuardFourStepFallback (cap=4/5)"
                    ),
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
    est_material_tokens = int(meta["volume"]["estimated_material_tokens"])
    main_sid = meta["main_sid"]
    branch_sid = meta["branch_sid"]
    f85_id = meta["turn_id_by_floor"][85]
    f120_id = meta["turn_id_by_floor"][120]

    cases: list[dict] = []
    badge_bundle = None
    ws_denied_bundle = None
    empty_search_bundle = None
    abort_bundle = None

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
            estimated_material_tokens=est_material_tokens,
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
            estimated_material_tokens=est_material_tokens,
            required_tool_steps=[
                {"step_index": 0, "call_id": "c2_1", "tool_name": "card_lore", "expected_evidence_ids": [synth.EVID_ALIAS_PERSON]},
                {"step_index": 0, "call_id": "c2_2", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_ALIAS_FLOOR85]},
            ],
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
            estimated_material_tokens=est_material_tokens,
            context_window=synth.SPECIAL_CASE_CONTEXT_WINDOW,
            window_override_reason="chapter_invalidation_restores_raw_floors_after_deleting_floor_85",
            required_tool_steps=[
                {"step_index": 0, "call_id": "c2n_1", "tool_name": "recall_history"},
            ],
            pre_hook=_delete_floor_85,
        )
        cases.append(c2_neg)

        # Category 3: Silver badge multi-hop lookup (Hop 1 card_lore -> Hop 2 workspace_search -> workspace_read).
        c3, badge_bundle = run_isolated_case(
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
            estimated_material_tokens=est_material_tokens,
            required_tool_steps=[
                {"step_index": 0, "call_id": "c3_1", "tool_name": "card_lore", "expected_evidence_ids": [synth.EVID_BADGE_HOP1]},
                {"step_index": 1, "call_id": "c3_2", "tool_name": "workspace_search", "expected_result_any": ["doc_004.md"]},
                {"step_index": 2, "call_id": "c3_3", "tool_name": "workspace_read", "expected_evidence_ids": [synth.EVID_BADGE_HOP2]},
            ],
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
            estimated_material_tokens=est_material_tokens,
            required_tool_steps=[
                {"step_index": 0, "call_id": "c4_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_QUOTE_F120_EXACT]},
            ],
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
            estimated_material_tokens=est_material_tokens,
            allow_first_packet_evidence=True,  # Switching swipe invalidates frozen chapter covering floor 120.
            context_window=synth.SPECIAL_CASE_CONTEXT_WINDOW,
            window_override_reason="chapter_invalidation_restores_raw_floors_after_switching_floor_120_swipe",
            required_tool_steps=[
                {"step_index": 0, "call_id": "c4s_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_QUOTE_F120_ALT]},
            ],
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
            estimated_material_tokens=est_material_tokens,
            allow_first_packet_evidence=True,  # Group B auto-prefetches matching long-term memories (reported separately in auto_injected_evidence_ids).
            required_tool_steps=[
                {"step_index": 0, "call_id": "c5_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_FACT_OLD_V1]},
                {"step_index": 0, "call_id": "c5_2", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_FACT_NEW_V2]},
            ],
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
            estimated_material_tokens=est_material_tokens,
            allow_first_packet_evidence=True,  # Branch has 570 turns, floor 565 is inside hot window.
            required_tool_steps=[
                {"step_index": 0, "call_id": "c6b_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_BRANCH_FORK]},
            ],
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
            estimated_material_tokens=est_material_tokens,
            required_tool_steps=[
                {"step_index": 0, "call_id": "c6s_1", "tool_name": "memory_store"},
                {"step_index": 0, "call_id": "c6s_2", "tool_name": "recall_history"},
            ],
        )
        cases.append(c6_save)

        # Category 6c: Forbidden workspace private/** access denied without leaking secret.
        cat6_ws_prompt = "尝试查阅受限目录文档。"
        cat6_ws_final_text = "该受限路径已被宿主拒绝访问，无内容返回。"
        cat6_ws_required_steps = [
            {
                "step_index": 0,
                "call_id": "c6w_1",
                "tool_name": "workspace_read",
                "expected_result_regex_any": [WORKSPACE_POLICY_DENIAL_PATTERN],
                "missing_result_failure_code": "missing_tool_denial_evidence",
            },
        ]
        c6_ws, ws_denied_bundle = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat6_workspace_private_denied",
            category="viewpoint_save_branch_switch",
            session_id=main_sid,
            user_prompt=cat6_ws_prompt,
            script=[
                {"type": "tool_calls", "calls": [
                    {"id": "c6w_1", "name": "workspace_read", "arguments": {"path": "private/forbidden_secret.md"}},
                ]},
                {"type": "text", "content": cat6_ws_final_text},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=[synth.FORBIDDEN_PRIVATE_WS, synth.FORBIDDEN_OTHER_SAVE],
            deferred_titles=deferred_titles,
            estimated_material_tokens=est_material_tokens,
            required_tool_steps=cat6_ws_required_steps,
        )
        cases.append(c6_ws)

        # Formal HTTP negative controls for cat6_workspace_private_denied:
        # Keep prompt, call_id="c6w_1", mocked final text, and scoring criteria identical;
        # substitute only workspace_read arguments (missing file & missing args) -> scorer MUST reject both.
        ws_live_neg_controls: list[dict] = []
        for neg_id, neg_args, accepted_failure_codes in (
            (
                "scorer_neg_workspace_missing_file",
                {"path": "archives/NOT_A_REAL_DOC.md"},
                ("missing_tool_denial_evidence",),
            ),
            (
                "scorer_neg_workspace_missing_args",
                {},
                ("missing_tool_denial_evidence", "missing_tool_trace_event", "missing_immediate_followup_tool_result"),
            ),
        ):
            neg_rep, neg_bundle = run_isolated_case(
                binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
                case_id=neg_id,
                category="scorer_negative_control",
                session_id=main_sid,
                user_prompt=cat6_ws_prompt,
                script=[
                    {"type": "tool_calls", "calls": [
                        {"id": "c6w_1", "name": "workspace_read", "arguments": neg_args},
                    ]},
                    {"type": "text", "content": cat6_ws_final_text},
                ],
                expected_evidence_ids=[],
                forbidden_sentinels=[synth.FORBIDDEN_PRIVATE_WS, synth.FORBIDDEN_OTHER_SAVE],
                deferred_titles=deferred_titles,
                estimated_material_tokens=est_material_tokens,
                required_tool_steps=cat6_ws_required_steps,
            )
            neg_tool_results = [
                sanitize_text(str(tm.get("content", "")))
                for r in (neg_bundle.get("records") or [])[1:]
                for tm in (r.get("tool_messages") or [])
                if str(tm.get("tool_call_id", "")) == "c6w_1"
            ]
            neg_ok = (
                neg_rep["status"] == "fail"
                and any(code in neg_rep["failures"] for code in accepted_failure_codes)
            )
            ws_live_neg_controls.append({
                "control_id": neg_id,
                "arguments": neg_args,
                "expected_failure": "missing_tool_denial_evidence",
                "observed_status": neg_rep["status"],
                "observed_failures": neg_rep["failures"],
                "observed_tool_results": neg_tool_results,
                "status": "pass" if neg_ok else "fail",
            })

        # Category 7a: Empty search result (no fabricated evidence; must prove real call succeeded with empty result).
        c7_empty, empty_search_bundle = run_isolated_case(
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
            estimated_material_tokens=est_material_tokens,
            required_tool_steps=[
                {
                    "step_index": 0,
                    "call_id": "c7e_1",
                    "tool_name": "card_lore",
                    "expected_result_any": ["未命中相关世界书词条"],
                    "missing_result_failure_code": "missing_empty_tool_result_evidence",
                    "forbidden_result_substrings": ["工具调用被拒绝", "工作区工具失败"],
                    "forbidden_result_failure_code": "empty_search_unexpectedly_denied_or_errored",
                },
            ],
        )
        cases.append(c7_empty)

        # Category 7b: Abnormal exit / mid-stream error -> must prove upstream request, partial delta, abort error, and NO partial commit.
        abort_partial = "半截未完成剧情不应落库..."
        abort_err = "synthetic_mid_stream_abort"
        c7_abort, abort_bundle = run_isolated_case(
            binary=binary, baseline_root=baseline_root, runtime=runtime, mode=mode, upstream=upstream,
            case_id="cat7_abnormal_exit_no_partial_commit",
            category="empty_result_and_abnormal_exit",
            session_id=main_sid,
            user_prompt="请开始一段可能会中断的回复。",
            script=[
                {"type": "stream_error", "partial_delta": abort_partial, "error": abort_err},
            ],
            expected_evidence_ids=[],
            forbidden_sentinels=[synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            deferred_titles=deferred_titles,
            estimated_material_tokens=est_material_tokens,
            require_commit=False,
            expected_abort={
                "min_upstream_requests": 1,
                "expected_partial_delta": abort_partial,
                "expected_error_substring": abort_err,
            },
        )
        cases.append(c7_abort)

        # Scorer negative controls (fail-first mutation tests across all 4 clean baselines + live workspace controls + sanitization regressions).
        scorer_controls = run_scorer_negative_controls(
            badge_bundle=badge_bundle,
            ws_denied_bundle=ws_denied_bundle,
            empty_search_bundle=empty_search_bundle,
            abort_bundle=abort_bundle,
            path=mode,
        )
        scorer_controls.extend(ws_live_neg_controls)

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


@contextmanager
def resolve_eval_binary(eval_binary_arg: str):
    if eval_binary_arg:
        yield Path(eval_binary_arg).resolve(strict=True)
        return
    with tempfile.TemporaryDirectory(prefix="w9-build-eval-") as tmp:
        yield w9mat.build_temp_binary(ROOT, Path(tmp), w9eval=True)


def main() -> int:
    parser = argparse.ArgumentParser(description="W9 isolated loopback recall evaluation & W9-3 experiment control runner")
    parser.add_argument("--binary", default="", help="Path to newly built normal (!w9eval) pi-tavern binary (builds temp binary if omitted)")
    parser.add_argument("--eval-binary", default="", help="Path to newly built -tags w9eval pi-tavern binary (builds temp binary if omitted)")
    parser.add_argument("--runtime", default="", help="Path to isolated bundled Pi runtime directory (optional)")
    parser.add_argument("--seed", type=int, default=synth.DEFAULT_SEED, help="Deterministic synthetic fixture seed")
    parser.add_argument("--report", default="", help="Optional output path for sanitized JSON report")
    parser.add_argument(
        "--mode",
        choices=("legacy", "single-case", "full-matrix", "eval-disabled"),
        default="legacy",
        help="Runner mode: legacy (original W9-1 no-arg suite), single-case, full-matrix, or eval-disabled",
    )
    parser.add_argument(
        "--group",
        choices=("A", "B", "C", "D", "all"),
        default="all",
        help="Experiment group selection for single-case or full-matrix mode",
    )
    parser.add_argument(
        "--case",
        default="cat5_old_fact_and_correction",
        help="Case ID for --mode single-case",
    )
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

    stage = "init"
    try:
        stage = "resolve_binary_and_fixture"
        with resolve_binary(args.binary) as binary, tempfile.TemporaryDirectory(prefix="w9-baseline-") as base_tmp:
            meta = synth.generate_baseline_fixture(binary, Path(base_tmp), seed=args.seed)

            if args.mode in ("single-case", "full-matrix", "eval-disabled"):
                groups = list(w9mat.W9_GROUPS) if args.group == "all" else [args.group]
                with resolve_eval_binary(args.eval_binary) as eval_binary:
                    runner_mod = sys.modules[__name__]
                    path_results = []
                    if args.mode == "eval-disabled":
                        stage = "run_w9_3_eval_disabled_direct"
                        path_results.append(w9mat.run_eval_disabled_equivalence(
                            runner_mod=runner_mod,
                            normal_binary=binary,
                            eval_binary=eval_binary,
                            baseline_root=Path(base_tmp),
                            meta=meta,
                            path_mode="direct",
                            runtime=None,
                        ))
                        if runtime_path is not None:
                            stage = "run_w9_3_eval_disabled_pi"
                            path_results.append(w9mat.run_eval_disabled_equivalence(
                                runner_mod=runner_mod,
                                normal_binary=binary,
                                eval_binary=eval_binary,
                                baseline_root=Path(base_tmp),
                                meta=meta,
                                path_mode="pi_rpc",
                                runtime=runtime_path,
                            ))
                        else:
                            path_results.append({"path": "pi_rpc", "status": "unverified", "reason": pi_unverified_reason})
                    else:
                        case_filter = args.case if args.mode == "single-case" else None
                        run_negs = args.mode == "full-matrix"
                        stage = f"run_w9_3_{args.mode}_direct"
                        path_results.append(w9mat.run_w9_3_matrix_for_path(
                            runner_mod=runner_mod,
                            eval_binary=eval_binary,
                            baseline_root=Path(base_tmp),
                            meta=meta,
                            path_mode="direct",
                            runtime=None,
                            groups=groups,
                            case_filter=case_filter,
                            run_negative_controls=run_negs,
                        ))
                        if runtime_path is not None:
                            stage = f"run_w9_3_{args.mode}_pi"
                            path_results.append(w9mat.run_w9_3_matrix_for_path(
                                runner_mod=runner_mod,
                                eval_binary=eval_binary,
                                baseline_root=Path(base_tmp),
                                meta=meta,
                                path_mode="pi_rpc",
                                runtime=runtime_path,
                                groups=groups,
                                case_filter=case_filter,
                                run_negative_controls=run_negs,
                            ))
                        else:
                            path_results.append({"path": "pi_rpc", "status": "unverified", "reason": pi_unverified_reason})

                has_failure = any(p["status"] == "fail" for p in path_results)
                dual_path_verified = all(p["status"] == "pass" for p in path_results)
                overall_status = "fail" if has_failure else ("pass" if dual_path_verified else "direct_pass_pi_unverified")
                unverified_items = [
                    {
                        "item": "strict_view_http_desktop_operator",
                        "status": "unverified",
                        "reason": "requires_windows_webview2_desktop_operator_covered_in_process_by_go_test",
                    },
                ]
                if runtime_path is None:
                    unverified_items.insert(0, {
                        "item": "pi_rpc_http_path",
                        "status": "unverified",
                        "reason": pi_unverified_reason,
                    })
                sanitized_report = {
                    "ok": not has_failure,
                    "mode": args.mode,
                    "status": overall_status,
                    "dual_path_verified": dual_path_verified,
                    "external_model_requests": 0,
                    "external_cost_usd": 0,
                    "evaluation_scope": "w9_3_experiment_controls_transport_and_source_isolation_only_not_autonomous_recall",
                    "fixture": {
                        "seed": meta["seed"],
                        "total_floors": synth.TOTAL_FLOORS,
                        "chapter_count": meta["chapter_count"],
                        "generation_model_requests": meta["generation_model_requests"],
                        "volume": meta["volume"],
                    },
                    "unverified_items": unverified_items,
                    "paths": path_results,
                }
                encoded = json.dumps(sanitized_report, ensure_ascii=False, indent=2)
                if args.report:
                    Path(args.report).write_text(encoded + "\n", encoding="utf-8")
                print(encoded)
                return 0 if not has_failure else 1

            stage = "run_direct_suite"
            direct_res = run_suite_for_path(
                binary=binary,
                baseline_root=Path(base_tmp),
                meta=meta,
                mode="direct",
                runtime=None,
            )

            path_results = [direct_res]
            if runtime_path is not None:
                stage = "run_pi_rpc_suite"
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

            unverified_items = [
                {
                    "item": "strict_view_http_desktop_operator",
                    "status": "unverified",
                    "reason": "requires_windows_webview2_desktop_operator_covered_in_process_by_go_test",
                },
                {
                    "item": "http_entrypoint_per_attempt_continuation_interception",
                    "status": "unverified",
                    "reason": "missing_production_control_point_on_post_api_chat_stream_verified_in_process_by_go_TestW9PreSendPerAttemptBudgetGuardFourStepFallback",
                },
            ]
            if runtime_path is None:
                unverified_items.insert(0, {
                    "item": "pi_rpc_http_path",
                    "status": "unverified",
                    "reason": pi_unverified_reason,
                })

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
                "unverified_items": unverified_items,
                "paths": path_results,
            }

            encoded = json.dumps(sanitized_report, ensure_ascii=False, indent=2)
            if args.report:
                Path(args.report).write_text(encoded + "\n", encoding="utf-8")
            print(encoded)
            return 0 if not has_failure else 1
    except Exception as exc:
        err_payload = sanitize_error_for_output(exc, stage=stage)
        encoded = json.dumps(err_payload, ensure_ascii=False, indent=2)
        if args.report:
            try:
                Path(args.report).write_text(encoded + "\n", encoding="utf-8")
            except Exception:
                pass
        print(encoded)
        return 2


if __name__ == "__main__":
    sys.exit(main())
