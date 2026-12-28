#!/usr/bin/env python3
"""Shared loopback upstream receiver for P0 (and reusable by P3 / P5).

Supports all 5 Pi 1.3.0 wire APIs across the 11 native P0 providers:
  - openai-completions:    deepseek, moonshotai, kimi-coding, zai, qwen-token-plan-cn
  - openai-responses:      openai, xai
  - anthropic-messages:    anthropic, minimax
  - google-generative-ai:  google
  - mistral-conversations: mistral

Design goals:
  - 0 external network traffic, $0 cost: binds strictly to 127.0.0.1.
  - Preserves native Pi providers, catalogs, and adapters by overriding ONLY
    baseUrl and fake apiKey in isolated models.json.
  - Strict protocol-aware request parsing and SSE response framing.
  - Extensible hooks (`request_validator`, `custom_responder`) so P3 (strict
    parameter rejection) and P5 (Gemini thoughtSignature / Chat reasoning
    round-trip) can reuse the exact same receiver without duplicating HTTP/SSE
    machinery.
  - Sanitized request recording (never logs raw secrets or local paths).
"""
from __future__ import annotations

from dataclasses import dataclass, field
import http.server
import json
import re
import socket
import threading
import time
from typing import Any, Callable
import urllib.parse

HOST = "127.0.0.1"


@dataclass(frozen=True)
class ProviderRouteSpec:
    provider: str
    api: str
    base_path: str
    expected_endpoint_suffix: str
    preferred_models: tuple[str, ...] = ()


# Canonical 5-API / 11-Provider P0 baseline matrix.
P0_ROUTE_SPECS: tuple[ProviderRouteSpec, ...] = (
    # openai-completions (5)
    ProviderRouteSpec(
        provider="deepseek",
        api="openai-completions",
        base_path="/deepseek/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=("deepseek-chat", "deepseek-flash"),
    ),
    ProviderRouteSpec(
        provider="moonshotai",
        api="openai-completions",
        base_path="/moonshotai/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=("kimi-k2.6", "kimi-k2.5"),
    ),
    ProviderRouteSpec(
        provider="kimi-coding",
        api="openai-completions",
        base_path="/kimi-coding/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=("k3", "k2p5"),
    ),
    ProviderRouteSpec(
        provider="zai",
        api="openai-completions",
        base_path="/zai/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=("glm-4.7", "glm-4.5"),
    ),
    ProviderRouteSpec(
        provider="qwen-token-plan-cn",
        api="openai-completions",
        base_path="/qwen-token-plan-cn/v1",
        expected_endpoint_suffix="/chat/completions",
        preferred_models=("qwen3.5-plus", "qwen3-coder-plus", "deepseek-v3.2"),
    ),
    # openai-responses (2)
    ProviderRouteSpec(
        provider="openai",
        api="openai-responses",
        base_path="/openai/v1",
        expected_endpoint_suffix="/responses",
        preferred_models=("gpt-4.1-mini", "gpt-4o-mini", "gpt-4"),
    ),
    ProviderRouteSpec(
        provider="xai",
        api="openai-responses",
        base_path="/xai/v1",
        expected_endpoint_suffix="/responses",
        preferred_models=("grok-4.3", "grok-4"),
    ),
    # anthropic-messages (2)
    ProviderRouteSpec(
        provider="anthropic",
        api="anthropic-messages",
        base_path="/anthropic",
        expected_endpoint_suffix="/v1/messages",
        preferred_models=("claude-sonnet-4-5", "claude-haiku-4-5", "claude-fable-5"),
    ),
    ProviderRouteSpec(
        provider="minimax",
        api="anthropic-messages",
        base_path="/minimax/anthropic",
        expected_endpoint_suffix="/v1/messages",
        preferred_models=("MiniMax-M2.7", "MiniMax-M2.5"),
    ),
    # google-generative-ai (1)
    ProviderRouteSpec(
        provider="google",
        api="google-generative-ai",
        base_path="/google/v1beta",
        expected_endpoint_suffix=":streamGenerateContent",
        preferred_models=("gemini-2.5-flash", "gemini-2.5-pro"),
    ),
    # mistral-conversations (1)
    ProviderRouteSpec(
        provider="mistral",
        api="mistral-conversations",
        base_path="/mistral",
        expected_endpoint_suffix="/v1/chat/completions",
        preferred_models=("mistral-medium-2508", "mistral-small-2506", "codestral-2508"),
    ),
)

SPECS_BY_PROVIDER: dict[str, ProviderRouteSpec] = {
    spec.provider: spec for spec in P0_ROUTE_SPECS
}


def fake_api_key_for(provider: str, token_tag: str = "v1") -> str:
    """Return a clearly synthetic loopback-only fake credential for a provider."""
    return f"p0-loopback-fake-{provider}-{token_tag}"


def build_isolated_models_json(
    base_url: str,
    *,
    providers: tuple[ProviderRouteSpec, ...] = P0_ROUTE_SPECS,
    exclude_providers: set[str] | None = None,
    key_overrides: dict[str, str] | None = None,
) -> dict[str, Any]:
    """Build isolated Pi models.json overriding ONLY baseUrl and fake apiKey.

    Native provider definitions, model catalogs, and wire adapters remain
    untouched in Pi 1.3.0.
    """
    excluded = exclude_providers or set()
    overrides = key_overrides or {}
    root = base_url.rstrip("/")
    out: dict[str, Any] = {}
    for spec in providers:
        if spec.provider in excluded:
            continue
        out[spec.provider] = {
            "baseUrl": f"{root}{spec.base_path}",
            "apiKey": overrides.get(spec.provider, fake_api_key_for(spec.provider)),
        }
    return {"providers": out}


def flatten_text(value: Any) -> str:
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return "\n".join(flatten_text(item) for item in value if item is not None)
    if isinstance(value, dict):
        parts: list[str] = []
        for key in ("text", "content", "value", "output", "result", "arguments"):
            if key in value and value[key] is not None:
                parts.append(flatten_text(value[key]))
        return "\n".join(p for p in parts if p)
    return ""


def parse_provider_request(
    spec: ProviderRouteSpec,
    path: str,
    query: str,
    headers: dict[str, str],
    body: dict[str, Any],
) -> dict[str, Any]:
    """Normalize an incoming request across all 5 Pi wire APIs."""
    api = spec.api
    lower_headers = {k.lower(): v for k, v in headers.items()}
    qs = urllib.parse.parse_qs(query)

    # Extract model ID.
    model = str(body.get("model") or "").strip()
    if api == "google-generative-ai" and not model:
        m = re.search(r"/models/([^/:?]+)", path)
        if m:
            model = urllib.parse.unquote(m.group(1))

    # Extract auth presence (never store raw secret in records).
    auth_present = False
    auth_value = ""
    if "authorization" in lower_headers:
        auth_value = lower_headers["authorization"]
        if auth_value.lower().startswith("bearer "):
            auth_value = auth_value[7:].strip()
        auth_present = bool(auth_value)
    elif "x-api-key" in lower_headers:
        auth_value = lower_headers["x-api-key"].strip()
        auth_present = bool(auth_value)
    elif "x-goog-api-key" in lower_headers:
        auth_value = lower_headers["x-goog-api-key"].strip()
        auth_present = bool(auth_value)
    elif "key" in qs and qs["key"]:
        auth_value = str(qs["key"][0]).strip()
        auth_present = bool(auth_value)

    declared_tools: list[str] = []
    tool_results: dict[str, str] = {}
    idless_tool_results: list[tuple[str, str]] = []
    text_parts: list[str] = []

    if api in ("openai-completions", "mistral-conversations"):
        for td in body.get("tools") or []:
            if not isinstance(td, dict):
                continue
            fn = td.get("function") if isinstance(td.get("function"), dict) else td
            name = str(fn.get("name") or "").strip()
            if name:
                declared_tools.append(name)
        for msg in body.get("messages") or []:
            if not isinstance(msg, dict):
                continue
            role = str(msg.get("role") or "")
            txt = flatten_text(msg.get("content"))
            if txt:
                text_parts.append(txt)
            if role in ("tool", "toolResult"):
                cid = str(msg.get("tool_call_id") or msg.get("call_id") or "").strip()
                if cid:
                    tool_results[cid] = txt

    elif api == "openai-responses":
        if isinstance(body.get("instructions"), str) and body["instructions"]:
            text_parts.append(body["instructions"])
        for td in body.get("tools") or []:
            if not isinstance(td, dict):
                continue
            name = str(td.get("name") or (td.get("function") or {}).get("name") or "").strip()
            if name:
                declared_tools.append(name)
        for item in body.get("input") or []:
            if not isinstance(item, dict):
                continue
            itype = str(item.get("type") or "")
            if itype == "function_call_output":
                cid = str(item.get("call_id") or "").strip()
                out_txt = flatten_text(item.get("output"))
                if out_txt:
                    text_parts.append(out_txt)
                if cid:
                    tool_results[cid] = out_txt
            else:
                txt = flatten_text(item.get("content"))
                if txt:
                    text_parts.append(txt)

    elif api == "anthropic-messages":
        sys_txt = flatten_text(body.get("system"))
        if sys_txt:
            text_parts.append(sys_txt)
        for td in body.get("tools") or []:
            if not isinstance(td, dict):
                continue
            name = str(td.get("name") or "").strip()
            if name and name != "__pi_deferred_placeholder__":
                declared_tools.append(name)
        for msg in body.get("messages") or []:
            if not isinstance(msg, dict):
                continue
            content = msg.get("content")
            if isinstance(content, list):
                for block in content:
                    if not isinstance(block, dict):
                        continue
                    btype = str(block.get("type") or "")
                    if btype == "tool_result":
                        cid = str(block.get("tool_use_id") or "").strip()
                        out_txt = flatten_text(block.get("content"))
                        if out_txt:
                            text_parts.append(out_txt)
                        if cid:
                            tool_results[cid] = out_txt
                    else:
                        txt = flatten_text(block)
                        if txt:
                            text_parts.append(txt)
            else:
                txt = flatten_text(content)
                if txt:
                    text_parts.append(txt)

    elif api == "google-generative-ai":
        sys_inst = body.get("systemInstruction") or body.get("system_instruction")
        if sys_inst is not None:
            txt = flatten_text(sys_inst)
            if txt:
                text_parts.append(txt)
        for tool_group in body.get("tools") or []:
            if not isinstance(tool_group, dict):
                continue
            for decl in tool_group.get("functionDeclarations") or tool_group.get("function_declarations") or []:
                if isinstance(decl, dict) and decl.get("name"):
                    declared_tools.append(str(decl["name"]).strip())
        for content in body.get("contents") or []:
            if not isinstance(content, dict):
                continue
            for part in content.get("parts") or []:
                if not isinstance(part, dict):
                    continue
                if isinstance(part.get("functionResponse"), dict):
                    fr = part["functionResponse"]
                    explicit_id = str(fr.get("id") or "").strip()
                    fname = str(fr.get("name") or "").strip()
                    out_txt = flatten_text(fr.get("response"))
                    if out_txt:
                        text_parts.append(out_txt)
                    if explicit_id:
                        tool_results[explicit_id] = out_txt
                    elif fname:
                        idless_tool_results.append((fname, out_txt))
                elif "text" in part and part["text"] is not None:
                    text_parts.append(str(part["text"]))

    return {
        "provider": spec.provider,
        "api": api,
        "path": path,
        "model": model,
        "auth_present": auth_present,
        "auth_value": auth_value,  # internal only; stripped from sanitized records
        "declared_tools": declared_tools,
        "tool_results": tool_results,
        "idless_tool_results": idless_tool_results,
        "text": "\n".join(text_parts),
    }


def make_tool_call_id(spec: ProviderRouteSpec, seq: int) -> str:
    """Create a wire-compatible tool call ID (9 alnum chars for Mistral)."""
    if spec.api == "mistral-conversations":
        return f"p0mst{seq:04d}"[:9]
    return f"p0call_{spec.provider.replace('-', '_')}_{seq:04d}"


@dataclass
class TurnScenario:
    """Per-turn behavior script for P0LoopbackUpstream.

    Modes:
      - "recall_and_reply": Step 1 issues recall_history(start_floor, end_floor, query);
        Step 2 requires matching tool_call_id AND expected_marker before replying.
      - "wrong_tool_correlation": Step 1 issues recall_history; Step 2 checks against
        an intentionally mismatched correlation ID and returns HTTP 400.
      - "stream_drop": Emits a partial text delta then abruptly drops the connection
        with no finish_reason / terminal event.
      - "hold_for_cancel": Emits a partial text delta then blocks until `release_event`
        is set or timeout expires (for deterministic client cancel testing).
      - "auth_revoked": Immediately returns HTTP 401 unauthorized.
      - "direct_reply": Returns a single-step final reply (used for strict view probe
        where recall_history is not declared).
    """

    mode: str = "recall_and_reply"
    tool_name: str = "recall_history"
    tool_args: dict[str, Any] = field(default_factory=lambda: {"start_floor": 1, "end_floor": 3, "query": "P0_MARKER"})
    expected_marker: str = ""
    reply_template: str = "P0_VERIFIED[{provider}]:{marker}"
    partial_delta_text: str = "P0_PARTIAL_SHOULD_NOT_COMMIT "
    hold_seconds: float = 15.0
    release_event: threading.Event | None = None
    first_chunk_sent_event: threading.Event | None = None
    expected_api_key: str | None = None


def _sse_bytes(data: Any, event: str | None = None) -> bytes:
    payload = data if isinstance(data, str) else json.dumps(data, ensure_ascii=False)
    if event:
        return f"event: {event}\ndata: {payload}\n\n".encode("utf-8")
    return f"data: {payload}\n\n".encode("utf-8")


def build_tool_call_sse(spec: ProviderRouteSpec, model: str, call_id: str, tool_name: str, tool_args: dict[str, Any]) -> list[bytes]:
    args_json = json.dumps(tool_args, ensure_ascii=False)
    api = spec.api
    if api in ("openai-completions", "mistral-conversations"):
        chunk1 = {
            "id": f"chatcmpl-{call_id}",
            "object": "chat.completion.chunk",
            "created": int(time.time()),
            "model": model,
            "choices": [{
                "index": 0,
                "delta": {
                    "role": "assistant",
                    "content": None,
                    "tool_calls": [{
                        "index": 0,
                        "id": call_id,
                        "type": "function",
                        "function": {"name": tool_name, "arguments": args_json},
                    }],
                },
                "finish_reason": None,
            }],
        }
        chunk2 = {
            "id": f"chatcmpl-{call_id}",
            "object": "chat.completion.chunk",
            "created": int(time.time()),
            "model": model,
            "choices": [{"index": 0, "delta": {}, "finish_reason": "tool_calls"}],
            "usage": {"prompt_tokens": 32, "completion_tokens": 12, "total_tokens": 44},
        }
        return [_sse_bytes(chunk1), _sse_bytes(chunk2), _sse_bytes("[DONE]")]

    if api == "openai-responses":
        resp_id = f"resp_{call_id}"
        item_id = f"fc_{call_id}"
        item_done = {
            "id": item_id,
            "type": "function_call",
            "call_id": call_id,
            "name": tool_name,
            "arguments": args_json,
            "status": "completed",
        }
        return [
            _sse_bytes({"type": "response.created", "response": {"id": resp_id, "status": "in_progress", "model": model}}, event="response.created"),
            _sse_bytes({"type": "response.output_item.added", "output_index": 0, "item": {**item_done, "arguments": "", "status": "in_progress"}}, event="response.output_item.added"),
            _sse_bytes({"type": "response.function_call_arguments.delta", "output_index": 0, "item_id": item_id, "delta": args_json}, event="response.function_call_arguments.delta"),
            _sse_bytes({"type": "response.function_call_arguments.done", "output_index": 0, "item_id": item_id, "arguments": args_json}, event="response.function_call_arguments.done"),
            _sse_bytes({"type": "response.output_item.done", "output_index": 0, "item": item_done}, event="response.output_item.done"),
            _sse_bytes({
                "type": "response.completed",
                "response": {
                    "id": resp_id,
                    "status": "completed",
                    "model": model,
                    "output": [item_done],
                    "usage": {"input_tokens": 32, "output_tokens": 12, "total_tokens": 44},
                },
            }, event="response.completed"),
        ]

    if api == "anthropic-messages":
        return [
            _sse_bytes({
                "type": "message_start",
                "message": {
                    "id": f"msg_{call_id}",
                    "type": "message",
                    "role": "assistant",
                    "model": model,
                    "content": [],
                    "stop_reason": None,
                    "stop_sequence": None,
                    "usage": {"input_tokens": 32, "output_tokens": 0},
                },
            }, event="message_start"),
            _sse_bytes({
                "type": "content_block_start",
                "index": 0,
                "content_block": {"type": "tool_use", "id": call_id, "name": tool_name, "input": {}},
            }, event="content_block_start"),
            _sse_bytes({
                "type": "content_block_delta",
                "index": 0,
                "delta": {"type": "input_json_delta", "partial_json": args_json},
            }, event="content_block_delta"),
            _sse_bytes({"type": "content_block_stop", "index": 0}, event="content_block_stop"),
            _sse_bytes({
                "type": "message_delta",
                "delta": {"stop_reason": "tool_use", "stop_sequence": None},
                "usage": {"output_tokens": 12},
            }, event="message_delta"),
            _sse_bytes({"type": "message_stop"}, event="message_stop"),
        ]

    if api == "google-generative-ai":
        chunk = {
            "responseId": f"goog_{call_id}",
            "candidates": [{
                "content": {
                    "role": "model",
                    "parts": [{
                        "functionCall": {
                            "id": call_id,
                            "name": tool_name,
                            "args": tool_args,
                        },
                    }],
                },
                "finishReason": "STOP",
                "index": 0,
            }],
            "usageMetadata": {
                "promptTokenCount": 32,
                "candidatesTokenCount": 12,
                "totalTokenCount": 44,
            },
        }
        return [_sse_bytes(chunk)]

    raise ValueError(f"unsupported api: {api}")


def build_text_reply_sse(
    spec: ProviderRouteSpec,
    model: str,
    reply_id: str,
    text: str,
    *,
    include_terminal: bool = True,
) -> list[bytes]:
    api = spec.api
    if api in ("openai-completions", "mistral-conversations"):
        chunks = [
            _sse_bytes({
                "id": f"chatcmpl-{reply_id}",
                "object": "chat.completion.chunk",
                "created": int(time.time()),
                "model": model,
                "choices": [{"index": 0, "delta": {"role": "assistant", "content": text}, "finish_reason": None}],
            }),
        ]
        if include_terminal:
            chunks.append(_sse_bytes({
                "id": f"chatcmpl-{reply_id}",
                "object": "chat.completion.chunk",
                "created": int(time.time()),
                "model": model,
                "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 48, "completion_tokens": 16, "total_tokens": 64},
            }))
            chunks.append(_sse_bytes("[DONE]"))
        return chunks

    if api == "openai-responses":
        resp_id = f"resp_{reply_id}"
        item_id = f"msg_{reply_id}"
        item_done = {
            "id": item_id,
            "type": "message",
            "role": "assistant",
            "status": "completed",
            "content": [{"type": "output_text", "text": text}],
        }
        chunks = [
            _sse_bytes({"type": "response.created", "response": {"id": resp_id, "status": "in_progress", "model": model}}, event="response.created"),
            _sse_bytes({"type": "response.output_item.added", "output_index": 0, "item": {"id": item_id, "type": "message", "role": "assistant", "status": "in_progress", "content": []}}, event="response.output_item.added"),
            _sse_bytes({"type": "response.content_part.added", "output_index": 0, "content_index": 0, "item_id": item_id, "part": {"type": "output_text", "text": ""}}, event="response.content_part.added"),
            _sse_bytes({"type": "response.output_text.delta", "output_index": 0, "content_index": 0, "item_id": item_id, "delta": text}, event="response.output_text.delta"),
        ]
        if include_terminal:
            chunks.extend([
                _sse_bytes({"type": "response.output_text.done", "output_index": 0, "content_index": 0, "item_id": item_id, "text": text}, event="response.output_text.done"),
                _sse_bytes({"type": "response.content_part.done", "output_index": 0, "content_index": 0, "item_id": item_id, "part": {"type": "output_text", "text": text}}, event="response.content_part.done"),
                _sse_bytes({"type": "response.output_item.done", "output_index": 0, "item": item_done}, event="response.output_item.done"),
                _sse_bytes({
                    "type": "response.completed",
                    "response": {
                        "id": resp_id,
                        "status": "completed",
                        "model": model,
                        "output": [item_done],
                        "usage": {"input_tokens": 48, "output_tokens": 16, "total_tokens": 64},
                    },
                }, event="response.completed"),
            ])
        return chunks

    if api == "anthropic-messages":
        chunks = [
            _sse_bytes({
                "type": "message_start",
                "message": {
                    "id": f"msg_{reply_id}",
                    "type": "message",
                    "role": "assistant",
                    "model": model,
                    "content": [],
                    "stop_reason": None,
                    "stop_sequence": None,
                    "usage": {"input_tokens": 48, "output_tokens": 0},
                },
            }, event="message_start"),
            _sse_bytes({
                "type": "content_block_start",
                "index": 0,
                "content_block": {"type": "text", "text": ""},
            }, event="content_block_start"),
            _sse_bytes({
                "type": "content_block_delta",
                "index": 0,
                "delta": {"type": "text_delta", "text": text},
            }, event="content_block_delta"),
        ]
        if include_terminal:
            chunks.extend([
                _sse_bytes({"type": "content_block_stop", "index": 0}, event="content_block_stop"),
                _sse_bytes({
                    "type": "message_delta",
                    "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                    "usage": {"output_tokens": 16},
                }, event="message_delta"),
                _sse_bytes({"type": "message_stop"}, event="message_stop"),
            ])
        return chunks

    if api == "google-generative-ai":
        cand: dict[str, Any] = {
            "content": {"role": "model", "parts": [{"text": text}]},
            "index": 0,
        }
        if include_terminal:
            cand["finishReason"] = "STOP"
        chunk: dict[str, Any] = {
            "responseId": f"goog_{reply_id}",
            "candidates": [cand],
        }
        if include_terminal:
            chunk["usageMetadata"] = {
                "promptTokenCount": 48,
                "candidatesTokenCount": 16,
                "totalTokenCount": 64,
            }
        return [_sse_bytes(chunk)]

    raise ValueError(f"unsupported api: {api}")


# Custom hook signature for P3 / P5 reuse:
# validator(spec, parsed_request, raw_body, headers) -> (status_code, error_dict) | None
RequestValidator = Callable[
    [ProviderRouteSpec, dict[str, Any], dict[str, Any], dict[str, str]],
    tuple[int, dict[str, Any]] | None,
]

# Custom responder signature for P3 / P5 reuse:
# responder(spec, parsed_request, raw_body, headers) -> (status_code, content_type, list[bytes]) | None
CustomResponder = Callable[
    [ProviderRouteSpec, dict[str, Any], dict[str, Any], dict[str, str]],
    tuple[int, str, list[bytes]] | None,
]


class _ThreadedHTTPServer(http.server.ThreadingHTTPServer):
    allow_reuse_address = True
    daemon_threads = True


class P0LoopbackUpstream:
    """Reusable multi-provider loopback HTTP/SSE upstream receiver."""

    def __init__(
        self,
        host: str = HOST,
        port: int = 0,
        *,
        specs: tuple[ProviderRouteSpec, ...] = P0_ROUTE_SPECS,
        request_validator: RequestValidator | None = None,
        custom_responder: CustomResponder | None = None,
    ) -> None:
        self._host = host
        self._specs = specs
        self._specs_by_prefix = sorted(
            specs, key=lambda s: len(s.base_path), reverse=True
        )
        self._request_validator = request_validator
        self._custom_responder = custom_responder

        self._lock = threading.Lock()
        self._scenarios: dict[str, TurnScenario] = {}
        self._default_scenario = TurnScenario()
        self._pending_calls: dict[str, str] = {}
        self._seq = 0
        self._records: list[dict[str, Any]] = []
        self._raw_texts: list[tuple[int, str, str]] = []  # (seq, provider, flattened_text)

        upstream = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt: str, *args: Any) -> None:
                return

            def do_POST(self) -> None:  # noqa: N802
                upstream._handle_post(self)

            def do_GET(self) -> None:  # noqa: N802
                body = json.dumps({"ok": True, "service": "p0-loopback-upstream"}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self._server = _ThreadedHTTPServer((self._host, port), Handler)
        self.port = int(self._server.server_address[1])
        self.base_url = f"http://{self._host}:{self.port}"
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=5)

    def __enter__(self) -> "P0LoopbackUpstream":
        return self

    def __exit__(self, *args: Any) -> None:
        self.close()

    def set_scenario(self, provider: str, scenario: TurnScenario) -> None:
        with self._lock:
            self._scenarios[provider] = scenario
            self._pending_calls.pop(provider, None)

    def set_default_scenario(self, scenario: TurnScenario) -> None:
        with self._lock:
            self._default_scenario = scenario

    def clear_pending(self, provider: str | None = None) -> None:
        with self._lock:
            if provider is None:
                self._pending_calls.clear()
            else:
                self._pending_calls.pop(provider, None)

    def records(self, provider: str | None = None) -> list[dict[str, Any]]:
        with self._lock:
            if provider is None:
                return [dict(r) for r in self._records]
            return [dict(r) for r in self._records if r.get("provider") == provider]

    def record_count(self, provider: str | None = None) -> int:
        with self._lock:
            if provider is None:
                return len(self._records)
            return sum(1 for r in self._records if r.get("provider") == provider)

    def contains_sentinel_in_requests(self, sentinel: str, since_seq: int = 0) -> int:
        """Count how many recorded upstream requests since `since_seq` contained `sentinel`."""
        if not sentinel:
            return 0
        with self._lock:
            return sum(
                1 for seq, _, txt in self._raw_texts
                if seq > since_seq and sentinel in txt
            )

    def _match_spec(self, path: str) -> ProviderRouteSpec | None:
        for spec in self._specs_by_prefix:
            if path == spec.base_path or path.startswith(spec.base_path + "/"):
                return spec
        return None

    def _send_json_error(self, handler: http.server.BaseHTTPRequestHandler, status: int, payload: dict[str, Any]) -> None:
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        handler.send_response(status)
        handler.send_header("Content-Type", "application/json")
        handler.send_header("Content-Length", str(len(raw)))
        handler.send_header("Connection", "close")
        handler.end_headers()
        handler.wfile.write(raw)

    def _handle_post(self, handler: http.server.BaseHTTPRequestHandler) -> None:
        parsed_url = urllib.parse.urlsplit(handler.path)
        path = parsed_url.path
        query = parsed_url.query

        length = int(handler.headers.get("Content-Length") or "0")
        raw_bytes = handler.rfile.read(length) if length > 0 else b"{}"
        try:
            body = json.loads(raw_bytes.decode("utf-8")) if raw_bytes else {}
        except json.JSONDecodeError:
            self._send_json_error(handler, 400, {"error": {"message": "invalid json body", "type": "invalid_request_error"}})
            return

        spec = self._match_spec(path)
        if spec is None:
            self._send_json_error(handler, 404, {"error": {"message": f"unknown provider path: {path}", "type": "not_found"}})
            return

        headers_dict = {k: v for k, v in handler.headers.items()}
        req_info = parse_provider_request(spec, path, query, headers_dict, body)

        with self._lock:
            self._seq += 1
            seq = self._seq
            scenario = self._scenarios.get(spec.provider, self._default_scenario)
            pending_call_id = self._pending_calls.get(spec.provider)

        # Record sanitized view (never store raw auth_value or full raw body).
        record: dict[str, Any] = {
            "seq": seq,
            "provider": spec.provider,
            "api": spec.api,
            "path": path,
            "model": req_info["model"],
            "authPresent": req_info["auth_present"],
            "declaredTools": list(req_info["declared_tools"]),
            "toolResultIds": sorted(req_info["tool_results"].keys()),
            "scenarioMode": scenario.mode,
            "status": 200,
            "action": "",
            "toolCallId": "",
            "toolResultCorrelated": False,
        }

        def save_record() -> None:
            with self._lock:
                self._records.append(record)
                self._raw_texts.append((seq, spec.provider, req_info["text"]))

        # Optional P3/P5 strict validator hook.
        if self._request_validator is not None:
            verr = self._request_validator(spec, req_info, body, headers_dict)
            if verr is not None:
                status, err_payload = verr
                record["status"] = status
                record["action"] = "validator_rejected"
                save_record()
                self._send_json_error(handler, status, err_payload)
                return

        # Optional P3/P5 custom responder hook.
        if self._custom_responder is not None:
            custom = self._custom_responder(spec, req_info, body, headers_dict)
            if custom is not None:
                status, content_type, chunks = custom
                record["status"] = status
                record["action"] = "custom_responder"
                save_record()
                handler.send_response(status)
                handler.send_header("Content-Type", content_type)
                handler.send_header("Cache-Control", "no-cache")
                handler.send_header("Connection", "close")
                handler.end_headers()
                for chunk in chunks:
                    handler.wfile.write(chunk)
                    handler.wfile.flush()
                return

        # Check auth revocation.
        if scenario.mode == "auth_revoked":
            record["status"] = 401
            record["action"] = "auth_revoked_401"
            save_record()
            self._send_json_error(handler, 401, {
                "error": {"message": "credential revoked for loopback route", "type": "authentication_error"},
            })
            return

        if scenario.expected_api_key and req_info["auth_value"] != scenario.expected_api_key:
            record["status"] = 401
            record["action"] = "api_key_mismatch_401"
            save_record()
            self._send_json_error(handler, 401, {
                "error": {"message": "unexpected api key for route", "type": "authentication_error"},
            })
            return

        # Handle stream drop fault.
        if scenario.mode == "stream_drop":
            chunks = build_text_reply_sse(
                spec,
                req_info["model"] or "unknown",
                f"drop_{seq}",
                scenario.partial_delta_text,
                include_terminal=False,
            )
            record["status"] = 200
            record["action"] = "stream_drop"
            record["partialDeltaEmitted"] = False
            handler.send_response(200)
            handler.send_header("Content-Type", "text/event-stream; charset=utf-8")
            handler.send_header("Cache-Control", "no-cache")
            handler.send_header("Connection", "close")
            handler.end_headers()
            try:
                for chunk in chunks:
                    handler.wfile.write(chunk)
                    handler.wfile.flush()
                record["partialDeltaEmitted"] = bool(chunks)
            except (BrokenPipeError, ConnectionResetError, OSError):
                pass
            finally:
                save_record()
            return

        # Handle hold-for-cancel fault.
        if scenario.mode == "hold_for_cancel":
            chunks = build_text_reply_sse(
                spec,
                req_info["model"] or "unknown",
                f"hold_{seq}",
                scenario.partial_delta_text,
                include_terminal=False,
            )
            record["status"] = 200
            record["action"] = "hold_for_cancel"
            save_record()
            handler.send_response(200)
            handler.send_header("Content-Type", "text/event-stream; charset=utf-8")
            handler.send_header("Cache-Control", "no-cache")
            handler.send_header("Connection", "close")
            handler.end_headers()
            try:
                for chunk in chunks:
                    handler.wfile.write(chunk)
                    handler.wfile.flush()
                if scenario.first_chunk_sent_event is not None:
                    scenario.first_chunk_sent_event.set()
                if scenario.release_event is not None:
                    scenario.release_event.wait(timeout=scenario.hold_seconds)
                else:
                    time.sleep(scenario.hold_seconds)
            except (BrokenPipeError, ConnectionResetError, OSError):
                pass
            return

        # Handle direct single-step reply (e.g. strict view probe).
        if scenario.mode == "direct_reply":
            reply_text = scenario.reply_template.format(
                provider=spec.provider,
                marker=scenario.expected_marker or "STRICT_OK",
            )
            chunks = build_text_reply_sse(spec, req_info["model"] or "unknown", f"direct_{seq}", reply_text, include_terminal=True)
            record["status"] = 200
            record["action"] = "direct_reply"
            save_record()
            self._write_sse(handler, chunks)
            return

        # Standard 2-step recall_history flow & wrong_tool_correlation fault.
        tool_results: dict[str, str] = req_info["tool_results"]
        idless_results: list[tuple[str, str]] = req_info.get("idless_tool_results") or []
        if not tool_results and not idless_results and pending_call_id is None:
            # Step 1: issue recall_history tool call.
            call_id = make_tool_call_id(spec, seq)
            with self._lock:
                self._pending_calls[spec.provider] = call_id
            chunks = build_tool_call_sse(
                spec,
                req_info["model"] or "unknown",
                call_id,
                scenario.tool_name,
                dict(scenario.tool_args),
            )
            record["status"] = 200
            record["action"] = "tool_call"
            record["toolCallId"] = call_id
            save_record()
            self._write_sse(handler, chunks)
            return

        # Step 2: verify tool call correlation and expected marker from real host tool return.
        expected_id = pending_call_id or ""
        if scenario.mode == "wrong_tool_correlation":
            # Deliberately require a different correlation ID to simulate/verify
            # strict tool-correlation failure handling end-to-end.
            expected_id = f"MISMATCHED_{expected_id}"

        matched_output = tool_results.get(expected_id)
        correlation_mode = "explicit_id"
        if (
            matched_output is None
            and scenario.mode != "wrong_tool_correlation"
            and spec.api == "google-generative-ai"
            and not tool_results
            and len(idless_results) == 1
            and idless_results[0][0] == scenario.tool_name
        ):
            # Gemini <3 (e.g. gemini-2.5-flash) omits functionResponse.id on the wire;
            # prove unique pairing by requiring exactly 1 functionResponse matching tool_name.
            matched_output = idless_results[0][1]
            correlation_mode = "unique_name_pair"

        if matched_output is None:
            with self._lock:
                self._pending_calls.pop(spec.provider, None)
            record["status"] = 400
            record["action"] = "tool_correlation_mismatch_400"
            record["toolCallId"] = expected_id
            save_record()
            self._send_json_error(handler, 400, {
                "error": {
                    "message": f"tool correlation mismatch: expected call_id={expected_id!r}, got={sorted(tool_results.keys())!r}",
                    "type": "invalid_request_error",
                },
            })
            return

        if scenario.expected_marker and scenario.expected_marker not in matched_output:
            with self._lock:
                self._pending_calls.pop(spec.provider, None)
            record["status"] = 400
            record["action"] = "tool_marker_missing_400"
            record["toolCallId"] = expected_id
            save_record()
            self._send_json_error(handler, 400, {
                "error": {
                    "message": f"tool result for call_id={expected_id!r} missing expected synthetic marker",
                    "type": "invalid_request_error",
                },
            })
            return

        with self._lock:
            self._pending_calls.pop(spec.provider, None)

        reply_text = scenario.reply_template.format(
            provider=spec.provider,
            marker=scenario.expected_marker or "OK",
        )
        chunks = build_text_reply_sse(
            spec,
            req_info["model"] or "unknown",
            f"final_{seq}",
            reply_text,
            include_terminal=True,
        )
        record["status"] = 200
        record["action"] = "final_reply"
        record["toolCallId"] = expected_id
        record["toolResultCorrelated"] = True
        record["correlationMode"] = correlation_mode
        save_record()
        self._write_sse(handler, chunks)

    @staticmethod
    def _write_sse(handler: http.server.BaseHTTPRequestHandler, chunks: list[bytes]) -> None:
        handler.send_response(200)
        handler.send_header("Content-Type", "text/event-stream; charset=utf-8")
        handler.send_header("Cache-Control", "no-cache")
        handler.send_header("Connection", "close")
        handler.end_headers()
        try:
            for chunk in chunks:
                handler.wfile.write(chunk)
                handler.wfile.flush()
        except (BrokenPipeError, ConnectionResetError, OSError):
            pass
