#!/usr/bin/env python3
"""Cross-process batch meter, frozen plan/authorization gate, and loopback gateway for W9-6.

Provides:
1. FrozenPlan builder + SHA-256 fingerprint (mode-independent so preflight and live
   yield the exact same plan_sha256, binding actual prompts, strict views, snapshot
   version, group order, runtime path, protocol, model, endpoint, and pricing) +
   one-time maintainer authorization verifier & atomic cross-process consumption ledger.
2. Trusted cross-process loopback HTTP metering server implementing:
   - POST /w9-meter/reserve
   - POST /w9-meter/settle
   - POST /w9-meter/tool-return
   - POST /w9-meter/revoke
   - GET  /w9-meter/status
   with cross-platform file-locked persistent state so restarting or spawning multiple
   independent pi-tavern processes cannot reset batch totals or replay one-time auth IDs.
3. Local loopback upstream gateway/inspector that sits between pi-tavern and the
   terminal upstream (rehearsal mock OR approved live endpoint):
   - Verifies an active, unconsumed, unsettled per-packet reservation for (batch_id,
     turn_id, packet) BEFORE every forward (blocks normal !w9eval binaries, missing
     or duplicate reservations, unreachable meter, expired/revoked batches).
   - Verifies actual request payload bytes, model, protocol path, and explicit output
     token limit against the frozen plan BEFORE every forward.
   - Enforces exact approved target URL, blocks all 3xx redirects, forbids auto-downgrade.
   - Injects real operator credentials ONLY on the outbound leg (never via CLI args,
     SQLite, settings, cards, or chat) and strips all X-Pi-Tavern-W9-* headers.
   - Captures every outbound HTTP request, response status, TTFT, total latency, and
     raw upstream usage WITHOUT double-reserving or double-settling the batch meter.
"""
from __future__ import annotations

import codecs
import contextlib
import datetime
import hashlib
import hmac
import http.client
import http.server
import json
import math
import os
from pathlib import Path
import secrets
import socketserver
import sys
import threading
import time
import urllib.parse

import w9_recall_synth as synth

HEADER_METER_TOKEN = "X-Pi-Tavern-W9-Meter-Token"
HEADER_RESERVATION_ID = "X-Pi-Tavern-W9-Reservation-Id"
ENV_TEST_AUTH_LEDGER = "W9_PILOT_TEST_AUTH_LEDGER_PATH"
PRICING_MODE_SYNTHETIC = "synthetic_rehearsal"
PRICING_MODE_LIVE = "live_authorized"

PILOT_MAX_QUESTION_HTTP = 4
PILOT_MAX_BATCH_HTTP = 60
PILOT_TURNS_TOTAL = 15  # 5 questions x 3 groups x 1 run
DEFAULT_SNAPSHOT_VERSION = "old-harbor-601-v1"


@contextlib.contextmanager
def _cross_process_file_lock(lock_path: Path, timeout: float = 15.0):
    """Cross-platform atomic lockfile (O_CREAT | O_EXCL) working on Linux & Windows."""
    lock_path.parent.mkdir(parents=True, exist_ok=True)
    deadline = time.monotonic() + timeout
    fd: int | None = None
    while True:
        try:
            fd = os.open(str(lock_path), os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
            os.write(fd, f"{os.getpid()}:{time.time()}\n".encode("ascii"))
            os.close(fd)
            fd = None
            break
        except FileExistsError:
            if time.monotonic() >= deadline:
                raise TimeoutError(f"timed out waiting for lockfile {lock_path}")
            time.sleep(0.01)
        except Exception:
            if fd is not None:
                try:
                    os.close(fd)
                except Exception:
                    pass
            raise
    try:
        yield
    finally:
        try:
            os.unlink(lock_path)
        except FileNotFoundError:
            pass


def _parse_iso_utc(raw: str | None) -> datetime.datetime | None:
    s = str(raw or "").strip()
    if not s:
        return None
    try:
        dt = datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=datetime.timezone.utc)
        return dt.astimezone(datetime.timezone.utc)
    except Exception:
        return None


SUPPORTED_PROTOCOLS: tuple[str, ...] = (
    "openai-completions",
    "openai-responses",
    "google-generative-ai",
    "anthropic-messages",
)

SUPPORTED_PROTOCOL_RUNTIME_PAIRS: frozenset[tuple[str, str]] = frozenset({
    ("openai-completions", "direct_http"),
    ("openai-completions", "bundled_pi"),
    ("openai-responses", "direct_http"),
    ("openai-responses", "bundled_pi"),
    ("google-generative-ai", "direct_http"),
    ("google-generative-ai", "bundled_pi"),
    ("anthropic-messages", "bundled_pi"),
})

PROTOCOL_USAGE_SEMANTICS: dict[str, dict[str, bool]] = {
    "openai-completions": {
        "cache_included_in_input": True,
        "thinking_included_in_output": True,
    },
    "openai-responses": {
        "cache_included_in_input": True,
        "thinking_included_in_output": True,
    },
    "google-generative-ai": {
        "cache_included_in_input": True,
        "thinking_included_in_output": False,
    },
    "anthropic-messages": {
        "cache_included_in_input": False,
        "thinking_included_in_output": True,
    },
}


def is_supported_protocol_runtime(protocol: str, runtime_path_kind: str) -> bool:
    return (str(protocol or "").strip(), str(runtime_path_kind or "").strip()) in SUPPORTED_PROTOCOL_RUNTIME_PAIRS


def _extract_gemini_model_from_path(path: str) -> str:
    clean = str(path or "").split("?", 1)[0]
    for prefix in ("/v1beta/models/", "/models/"):
        if clean.startswith(prefix) and clean.endswith(":streamGenerateContent"):
            encoded = clean[len(prefix) : -len(":streamGenerateContent")]
            if encoded and "/" not in encoded:
                return urllib.parse.unquote(encoded)
    return ""


def is_model_inference_path(path: str) -> bool:
    clean = str(path or "").split("?", 1)[0]
    if clean in ("/v1/chat/completions", "/v1/responses", "/v1/messages"):
        return True
    return bool(_extract_gemini_model_from_path(clean))


def allowed_paths_for_protocol(protocol: str, model_version: str = "") -> tuple[str, ...]:
    if protocol == "openai-completions":
        return ("/v1/chat/completions",)
    if protocol == "openai-responses":
        return ("/v1/responses",)
    if protocol == "anthropic-messages":
        return ("/v1/messages",)
    if protocol == "google-generative-ai":
        mv = str(model_version or "").strip()
        if not mv:
            raise ValueError("google-generative-ai requires non-empty model_version for allowed paths")
        esc = urllib.parse.quote(mv, safe="-._~:@")
        paths = [
            f"/v1beta/models/{esc}:streamGenerateContent",
            f"/models/{esc}:streamGenerateContent",
        ]
        if esc != mv:
            paths.extend([
                f"/v1beta/models/{mv}:streamGenerateContent",
                f"/models/{mv}:streamGenerateContent",
            ])
        return tuple(dict.fromkeys(paths))
    raise ValueError(f"unsupported frozen protocol: {protocol!r}")


def path_matches_protocol(protocol: str, path: str, model_version: str = "") -> bool:
    clean = str(path or "").split("?", 1)[0]
    if protocol == "google-generative-ai":
        path_model = _extract_gemini_model_from_path(clean)
        if not path_model:
            return False
        if model_version and path_model != model_version:
            return False
        return True
    try:
        return clean in allowed_paths_for_protocol(protocol, model_version=model_version)
    except ValueError:
        return False


def _req_nonneg_int(val) -> tuple[int | None, bool]:
    """Parse an optional non-negative integer; returns (int_or_None, is_valid)."""
    if val is None:
        return None, True
    if isinstance(val, bool) or not isinstance(val, int) or val < 0:
        return None, False
    return val, True


def normalize_protocol_usage(protocol: str, raw_usage: dict | None) -> dict:
    """Normalize raw provider usage strictly per protocol inclusion semantics.

    Never double-bills cached or thinking tokens and never treats missing/invalid
    usage as $0 free.
    """
    sem = PROTOCOL_USAGE_SEMANTICS.get(protocol)
    if sem is None:
        return {
            "present": False,
            "valid": False,
            "error": f"unsupported_protocol:{protocol}",
            "protocol": protocol,
            "cache_included_in_input": None,
            "thinking_included_in_output": None,
            "uncached_input_tokens": None,
            "cache_read_tokens": None,
            "cache_write_tokens": None,
            "total_input_tokens": None,
            "output_tokens": None,
            "thinking_tokens": None,
            "thinking_reported": False,
            "billable_output_tokens": None,
        }

    base = {
        "present": False,
        "valid": False,
        "error": None,
        "protocol": protocol,
        "cache_included_in_input": sem["cache_included_in_input"],
        "thinking_included_in_output": sem["thinking_included_in_output"],
        "uncached_input_tokens": None,
        "cache_read_tokens": None,
        "cache_write_tokens": None,
        "total_input_tokens": None,
        "output_tokens": None,
        "thinking_tokens": None,
        "thinking_reported": False,
        "billable_output_tokens": None,
    }
    if not isinstance(raw_usage, dict) or not raw_usage:
        base["error"] = "missing_usage"
        return base

    if protocol == "openai-completions":
        in_tok, ok_in = _req_nonneg_int(raw_usage.get("prompt_tokens"))
        out_tok, ok_out = _req_nonneg_int(raw_usage.get("completion_tokens"))
        p_det = raw_usage.get("prompt_tokens_details") if isinstance(raw_usage.get("prompt_tokens_details"), dict) else {}
        c_det = raw_usage.get("completion_tokens_details") if isinstance(raw_usage.get("completion_tokens_details"), dict) else {}
        c_read, ok_cr = _req_nonneg_int(p_det.get("cached_tokens", 0))
        c_write, ok_cw = _req_nonneg_int(p_det.get("cache_creation_tokens", 0))
        if "reasoning_tokens" in c_det and c_det.get("reasoning_tokens") is not None:
            think, ok_th = _req_nonneg_int(c_det.get("reasoning_tokens"))
            think_reported = True
        else:
            think, ok_th = None, True
            think_reported = False
        if not (ok_in and ok_out and ok_cr and ok_cw and ok_th) or in_tok is None or out_tok is None:
            base["present"] = True
            base["error"] = "invalid_or_incomplete_usage"
            return base
        assert c_read is not None and c_write is not None
        if c_read > in_tok:
            base["present"] = True
            base["error"] = "cache_read_exceeds_input"
            return base
        if think is not None and think > out_tok:
            base["present"] = True
            base["error"] = "thinking_exceeds_output"
            return base
        base.update({
            "present": True,
            "valid": True,
            "uncached_input_tokens": in_tok - c_read,
            "cache_read_tokens": c_read,
            "cache_write_tokens": c_write,
            "total_input_tokens": in_tok,
            "output_tokens": out_tok,
            "thinking_tokens": think,
            "thinking_reported": think_reported,
            "billable_output_tokens": out_tok,
        })
        return base

    if protocol == "openai-responses":
        in_tok, ok_in = _req_nonneg_int(raw_usage.get("input_tokens"))
        out_tok, ok_out = _req_nonneg_int(raw_usage.get("output_tokens"))
        i_det = raw_usage.get("input_tokens_details") if isinstance(raw_usage.get("input_tokens_details"), dict) else {}
        o_det = raw_usage.get("output_tokens_details") if isinstance(raw_usage.get("output_tokens_details"), dict) else {}
        c_read, ok_cr = _req_nonneg_int(i_det.get("cached_tokens", 0))
        c_write, ok_cw = _req_nonneg_int(i_det.get("cache_creation_tokens", 0))
        if "reasoning_tokens" in o_det and o_det.get("reasoning_tokens") is not None:
            think, ok_th = _req_nonneg_int(o_det.get("reasoning_tokens"))
            think_reported = True
        else:
            think, ok_th = None, True
            think_reported = False
        if not (ok_in and ok_out and ok_cr and ok_cw and ok_th) or in_tok is None or out_tok is None:
            base["present"] = True
            base["error"] = "invalid_or_incomplete_usage"
            return base
        assert c_read is not None and c_write is not None
        if c_read > in_tok:
            base["present"] = True
            base["error"] = "cache_read_exceeds_input"
            return base
        if think is not None and think > out_tok:
            base["present"] = True
            base["error"] = "thinking_exceeds_output"
            return base
        base.update({
            "present": True,
            "valid": True,
            "uncached_input_tokens": in_tok - c_read,
            "cache_read_tokens": c_read,
            "cache_write_tokens": c_write,
            "total_input_tokens": in_tok,
            "output_tokens": out_tok,
            "thinking_tokens": think,
            "thinking_reported": think_reported,
            "billable_output_tokens": out_tok,
        })
        return base

    if protocol == "google-generative-ai":
        in_tok, ok_in = _req_nonneg_int(raw_usage.get("promptTokenCount"))
        cand_tok, ok_out = _req_nonneg_int(raw_usage.get("candidatesTokenCount"))
        c_read, ok_cr = _req_nonneg_int(raw_usage.get("cachedContentTokenCount", 0))
        if "thoughtsTokenCount" in raw_usage and raw_usage.get("thoughtsTokenCount") is not None:
            think, ok_th = _req_nonneg_int(raw_usage.get("thoughtsTokenCount"))
            think_reported = True
        else:
            think, ok_th = None, True
            think_reported = False
        if not (ok_in and ok_out and ok_cr and ok_th) or in_tok is None or cand_tok is None:
            base["present"] = True
            base["error"] = "invalid_or_incomplete_usage"
            return base
        assert c_read is not None
        if c_read > in_tok:
            base["present"] = True
            base["error"] = "cache_read_exceeds_input"
            return base
        base.update({
            "present": True,
            "valid": True,
            "uncached_input_tokens": in_tok - c_read,
            "cache_read_tokens": c_read,
            "cache_write_tokens": 0,
            "total_input_tokens": in_tok,
            "output_tokens": cand_tok,
            "thinking_tokens": think,
            "thinking_reported": think_reported,
            "billable_output_tokens": cand_tok + (think if think is not None else 0),
        })
        return base

    if protocol == "anthropic-messages":
        uncached_in, ok_in = _req_nonneg_int(raw_usage.get("input_tokens"))
        out_tok, ok_out = _req_nonneg_int(raw_usage.get("output_tokens"))
        c_read, ok_cr = _req_nonneg_int(raw_usage.get("cache_read_input_tokens", 0))
        c_write, ok_cw = _req_nonneg_int(raw_usage.get("cache_creation_input_tokens", 0))
        if "thinking_tokens" in raw_usage and raw_usage.get("thinking_tokens") is not None:
            think, ok_th = _req_nonneg_int(raw_usage.get("thinking_tokens"))
            think_reported = True
        else:
            think, ok_th = None, True
            think_reported = False
        if not (ok_in and ok_out and ok_cr and ok_cw and ok_th) or uncached_in is None or out_tok is None:
            base["present"] = True
            base["error"] = "invalid_or_incomplete_usage"
            return base
        assert c_read is not None and c_write is not None
        if think is not None and think > out_tok:
            base["present"] = True
            base["error"] = "thinking_exceeds_output"
            return base
        base.update({
            "present": True,
            "valid": True,
            "uncached_input_tokens": uncached_in,
            "cache_read_tokens": c_read,
            "cache_write_tokens": c_write,
            "total_input_tokens": uncached_in + c_read + c_write,
            "output_tokens": out_tok,
            "thinking_tokens": think,
            "thinking_reported": think_reported,
            "billable_output_tokens": out_tok,
        })
        return base

    return base


def compute_protocol_usage_cost(
    protocol: str,
    raw_usage: dict | None,
    price: dict,
    bound: dict,
) -> dict:
    """Compute exact per-packet cost using protocol inclusion semantics without double-billing.

    Missing/invalid usage or unconfirmed media/surcharge items are NEVER treated as $0 free;
    their provable upper bound is held in held_unknown_usd.
    """
    per_packet_upper, blockers = compute_provable_per_packet_upper_bound(price, bound, protocol=protocol)
    norm = normalize_protocol_usage(protocol, raw_usage)
    if per_packet_upper is None or blockers:
        return {
            "ok": False,
            "blockers": blockers,
            "normalized_usage": norm,
            "settled_usd": 0.0,
            "held_unknown_usd": None,
            "has_unknown": True,
        }
    if not norm["present"] or not norm["valid"]:
        return {
            "ok": True,
            "blockers": [],
            "normalized_usage": norm,
            "settled_usd": 0.0,
            "held_unknown_usd": per_packet_upper,
            "has_unknown": True,
        }

    p_in = float(price["input_per_million_usd"])
    p_out = float(price["output_per_million_usd"])
    p_read = float(price["cache_read_per_million_usd"])
    p_write = float(price["cache_write_per_million_usd"])
    p_think = float(price["thinking_per_million_usd"]) if price.get("thinking_per_million_usd") is not None else p_out
    p_surcharge = float(price["surcharge_max_usd"])

    uncached_in = int(norm["uncached_input_tokens"])
    c_read = int(norm["cache_read_tokens"])
    c_write = int(norm["cache_write_tokens"])
    out_tok = int(norm["output_tokens"])
    think_reported = bool(norm.get("thinking_reported"))
    think_tok = norm.get("thinking_tokens")

    held_unknown = 0.0
    has_unknown = False

    in_usd = (uncached_in / 1e6) * p_in + (c_read / 1e6) * p_read + (c_write / 1e6) * p_write
    if norm["thinking_included_in_output"]:
        if think_reported and think_tok is not None:
            visible_out = out_tok - int(think_tok)
            out_usd = (visible_out / 1e6) * p_out + (int(think_tok) / 1e6) * p_think
        else:
            out_usd = (out_tok / 1e6) * p_out
            if p_think > p_out:
                held_unknown += (out_tok / 1e6) * (p_think - p_out)
                has_unknown = True
    else:
        if think_reported and think_tok is not None:
            out_usd = (out_tok / 1e6) * p_out + (int(think_tok) / 1e6) * p_think
        else:
            out_usd = (out_tok / 1e6) * p_out
            max_thinking = int(bound.get("max_thinking_tokens") or 0)
            think_upper = (max_thinking / 1e6) * p_think
            if think_upper > 0:
                held_unknown += think_upper
                has_unknown = True

    settled = in_usd + out_usd

    if bool(bound.get("has_inline_media", False)):
        media_fee = float(bound.get("media_surcharge_usd") or 0.0)
        if media_fee > 0:
            held_unknown += media_fee
            has_unknown = True
    if p_surcharge > 0:
        held_unknown += p_surcharge
        has_unknown = True

    return {
        "ok": True,
        "blockers": [],
        "normalized_usage": norm,
        "settled_usd": round(settled, 10),
        "held_unknown_usd": round(held_unknown, 10),
        "has_unknown": has_unknown,
    }


def compute_provable_per_packet_upper_bound(
    price: dict,
    bound: dict,
    *,
    protocol: str | None = None,
) -> tuple[float | None, list[str]]:
    """Compute provable per-packet billing upper bound per AGENTIC_RECALL_REVIEW.md §3.3.6."""
    blockers: list[str] = []
    if not isinstance(price, dict):
        return None, ["missing_pricing_table"]
    if not isinstance(bound, dict):
        return None, ["missing_request_upper_bound"]

    # Metering coverage gate: any unverified coverage or unverified billing item blocks execution.
    for container in (price, bound):
        cov = container.get("metering_coverage")
        if cov is not None and str(cov).strip() != "verified":
            blockers.append("unverified_metering_coverage")
        if container.get("metering_coverage_verified") is False:
            blockers.append("unverified_metering_coverage")
        unverified_items = container.get("unverified_billing_items")
        if isinstance(unverified_items, list) and len(unverified_items) > 0:
            blockers.append("unverified_billing_items")

    def _req_nonneg(d: dict, key: str) -> float | None:
        v = d.get(key)
        if v is None or isinstance(v, bool) or not isinstance(v, (int, float)):
            blockers.append(f"unknown_{key}")
            return None
        fv = float(v)
        if math.isnan(fv) or math.isinf(fv) or fv < 0:
            blockers.append(f"invalid_{key}")
            return None
        return fv

    max_in = bound.get("max_input_tokens")
    max_out = bound.get("max_output_tokens")
    max_prefix = bound.get("max_prefix_tokens", 0)
    max_thinking = bound.get("max_thinking_tokens", 0)
    if not isinstance(max_in, int) or isinstance(max_in, bool) or max_in <= 0:
        blockers.append("invalid_max_input_tokens")
    if not isinstance(max_out, int) or isinstance(max_out, bool) or max_out <= 0:
        blockers.append("invalid_max_output_tokens")
    if not isinstance(max_prefix, int) or isinstance(max_prefix, bool) or max_prefix < 0:
        blockers.append("invalid_max_prefix_tokens")
    if not isinstance(max_thinking, int) or isinstance(max_thinking, bool) or max_thinking < 0:
        blockers.append("invalid_max_thinking_tokens")

    p_in = _req_nonneg(price, "input_per_million_usd")
    p_out = _req_nonneg(price, "output_per_million_usd")
    p_read = _req_nonneg(price, "cache_read_per_million_usd")
    p_write = _req_nonneg(price, "cache_write_per_million_usd")
    p_surcharge = _req_nonneg(price, "surcharge_max_usd")
    if not str(price.get("version") or "").strip():
        blockers.append("missing_pricing_table_version")

    p_think: float | None = p_out
    if "thinking_per_million_usd" in price:
        p_think = _req_nonneg(price, "thinking_per_million_usd")
    elif max_thinking > 0 and p_out is None:
        blockers.append("unknown_thinking_per_million_usd")

    has_media = bool(bound.get("has_inline_media", False))
    media_fee = 0.0
    if has_media:
        mf = _req_nonneg(bound, "media_surcharge_usd")
        if mf is not None:
            media_fee = mf

    if blockers:
        return None, sorted(set(blockers))

    assert p_in is not None and p_out is not None and p_read is not None and p_write is not None and p_surcharge is not None
    assert p_think is not None
    in_rate = max(p_in, p_read)
    sem = PROTOCOL_USAGE_SEMANTICS.get(protocol or "", {})
    thinking_included = sem.get("thinking_included_in_output", True)
    if thinking_included:
        out_rate = max(p_out, p_think)
        out_cost = (float(max_out) / 1e6) * out_rate
    else:
        # Protocols where thinking/thoughts are reported separately from candidates
        # (e.g. google-generative-ai): add max_thinking_tokens bound when declared,
        # and use max(p_out, p_think) for max_out to remain provably conservative.
        out_cost = (float(max_out) / 1e6) * max(p_out, p_think) + (float(max_thinking) / 1e6) * p_think

    upper = (
        (float(max_in) / 1e6) * in_rate
        + out_cost
        + (float(max_prefix) / 1e6) * p_write
        + p_surcharge
        + media_fee
    )
    if math.isnan(upper) or math.isinf(upper) or upper < 0:
        return None, ["invalid_computed_upper_bound"]
    return round(upper, 10), []


def _normalize_strict_view(sv: dict | None) -> dict | None:
    if not isinstance(sv, dict):
        return None
    return {
        "strict": bool(sv.get("strict", False)),
        "present": list(sv.get("present") or []),
        "allow_retrieval": bool(sv.get("allow_retrieval", False)),
    }


def build_frozen_plan(
    *,
    mode: str,
    seed: int,
    question_order: list[dict],
    model_version: str,
    protocol: str,
    endpoint: str,
    context_window: int,
    max_tool_steps: int,
    max_question_http: int,
    max_batch_http: int,
    pricing_table: dict | None,
    upper_bound: dict | None,
    max_question_usd: float | None,
    max_batch_usd: float | None,
    runtime_path_kind: str = "bundled_pi",
    snapshot_version: str = DEFAULT_SNAPSHOT_VERSION,
) -> dict:
    """Build a deterministic, reviewable frozen execution plan with SHA-256 fingerprint.

    IMPORTANT: `mode` ("preflight" vs "live") is intentionally excluded from `plan_core`
    so that running `preflight` with the exact same execution parameters produces the
    EXACT `plan_sha256` that `live` mode verifies and binds to the one-time authorization.
    `question_set_fingerprint` binds actual prompts, strict views / permissions, group
    orders, lookup flags, and snapshot version (never answer keys or forbidden markers).
    """
    blockers: list[str] = []
    if not str(model_version or "").strip():
        blockers.append("missing_model_version")
    if protocol not in SUPPORTED_PROTOCOLS:
        blockers.append("missing_or_unsupported_protocol")
    elif not is_supported_protocol_runtime(protocol, runtime_path_kind):
        blockers.append(f"unsupported_protocol_runtime_pair:{protocol}:{runtime_path_kind}")
    if not str(endpoint or "").strip():
        blockers.append("missing_endpoint")
    if not isinstance(context_window, int) or context_window <= 0:
        blockers.append("missing_context_window")
    if max_question_http <= 0 or max_question_http > PILOT_MAX_QUESTION_HTTP:
        blockers.append("invalid_max_question_http")
    if max_batch_http <= 0 or max_batch_http > PILOT_MAX_BATCH_HTTP:
        blockers.append("invalid_max_batch_http")

    per_packet_upper, cost_blockers = compute_provable_per_packet_upper_bound(
        pricing_table or {},
        upper_bound or {},
        protocol=protocol,
    )
    blockers.extend(cost_blockers)

    if max_question_usd is None or not isinstance(max_question_usd, (int, float)) or max_question_usd < 0:
        blockers.append("missing_max_question_usd")
    if max_batch_usd is None or not isinstance(max_batch_usd, (int, float)) or max_batch_usd < 0:
        blockers.append("missing_max_batch_usd")

    if mode in ("live", "preflight"):
        if pricing_table is not None and pricing_table.get("pricing_mode") != PRICING_MODE_LIVE:
            blockers.append("live_requires_live_authorized_pricing_mode")
        if endpoint:
            parsed = urllib.parse.urlparse(endpoint)
            if parsed.scheme not in ("https", "http") or not parsed.hostname:
                blockers.append("invalid_live_endpoint")

    q_fingerprint_payload = []
    q_public_order = []
    for q in question_order:
        sv = _normalize_strict_view(q.get("strict_view"))
        prompt_str = str(q.get("prompt") or "")
        q_fingerprint_payload.append({
            "question_id": q["question_id"],
            "group_order": list(q["group_order"]),
            "prompt": prompt_str,
            "strict_view": sv,
            "needs_lookup": bool(q.get("needs_lookup", False)),
            "expects_cd_identical_first_packet": bool(q.get("expects_cd_identical_first_packet", False)),
        })
        q_public_order.append({
            "question_id": q["question_id"],
            "group_order": list(q["group_order"]),
            "strict_view": sv,
            "prompt_sha256": hashlib.sha256(prompt_str.encode("utf-8")).hexdigest()[:16],
        })

    question_set_fingerprint = hashlib.sha256(
        json.dumps(
            {"snapshot_version": snapshot_version, "questions": q_fingerprint_payload},
            sort_keys=True,
            ensure_ascii=False,
            separators=(",", ":"),
        ).encode("utf-8")
    ).hexdigest()

    worst_case_batch_usd = (
        round(per_packet_upper * max_batch_http, 10) if per_packet_upper is not None else None
    )

    plan_core = {
        "schema_version": "w9-6-frozen-plan-v2",
        "snapshot_version": snapshot_version,
        "seed": seed,
        "runtime_path_kind": runtime_path_kind,
        "question_set_fingerprint": question_set_fingerprint,
        "question_order": q_public_order,
        "planned_turns": sum(len(q["group_order"]) for q in question_order),
        "model_version": model_version,
        "protocol": protocol,
        "endpoint": endpoint,
        "context_window": context_window,
        "max_tool_steps": max_tool_steps,
        "max_question_http": max_question_http,
        "max_batch_http": max_batch_http,
        "pricing_table": pricing_table,
        "request_upper_bound": upper_bound,
        "provable_per_packet_upper_usd": per_packet_upper,
        "worst_case_batch_upper_usd": worst_case_batch_usd,
        "max_question_usd": max_question_usd,
        "max_batch_usd": max_batch_usd,
        "formal_statistical_conclusion": "inconclusive",
    }
    plan_sha256 = hashlib.sha256(
        json.dumps(plan_core, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    ).hexdigest()

    return {
        **plan_core,
        "invocation_mode": mode,
        "plan_sha256": plan_sha256,
        "blockers": sorted(set(blockers)),
        "ready_for_execution": len(blockers) == 0,
    }


def verify_live_authorization(
    frozen_plan: dict,
    auth_doc: dict | None,
    *,
    now_utc: datetime.datetime | None = None,
) -> tuple[bool, list[str]]:
    """Fail-closed verifier for one-time maintainer authorization bound to exact frozen plan."""
    errors: list[str] = []
    if frozen_plan.get("blockers"):
        errors.extend([f"plan_blocker:{b}" for b in frozen_plan["blockers"]])
    if not isinstance(auth_doc, dict):
        return False, errors + ["missing_live_authorization"]

    if auth_doc.get("revoked") is True:
        errors.append("authorization_revoked")
    if not str(auth_doc.get("one_time_auth_id") or "").strip():
        errors.append("missing_one_time_auth_id")
    if not str(auth_doc.get("maintainer") or "").strip():
        errors.append("missing_maintainer_identity")
    if auth_doc.get("plan_sha256") != frozen_plan.get("plan_sha256"):
        errors.append("plan_sha256_mismatch")
    if auth_doc.get("pricing_mode") != PRICING_MODE_LIVE:
        errors.append("simulated_pricing_cannot_authorize_live")
    if auth_doc.get("approved_endpoint") != frozen_plan.get("endpoint"):
        errors.append("approved_endpoint_mismatch")
    if auth_doc.get("approved_model") != frozen_plan.get("model_version"):
        errors.append("approved_model_mismatch")
    if auth_doc.get("approved_protocol") is not None and auth_doc.get("approved_protocol") != frozen_plan.get("protocol"):
        errors.append("approved_protocol_mismatch")
    if auth_doc.get("approved_runtime_path") is not None and auth_doc.get("approved_runtime_path") != frozen_plan.get("runtime_path_kind"):
        errors.append("approved_runtime_path_mismatch")

    exp_raw = str(auth_doc.get("expires_at") or "").strip()
    if not exp_raw:
        errors.append("missing_expires_at")
    else:
        exp_dt = _parse_iso_utc(exp_raw)
        if exp_dt is None:
            errors.append("invalid_expires_at")
        else:
            now_dt = now_utc or datetime.datetime.now(datetime.timezone.utc)
            if exp_dt <= now_dt:
                errors.append("authorization_expired")

    auth_http_cap = auth_doc.get("max_batch_http")
    if not isinstance(auth_http_cap, int) or auth_http_cap <= 0 or auth_http_cap > PILOT_MAX_BATCH_HTTP:
        errors.append("invalid_auth_max_batch_http")
    elif auth_http_cap < int(frozen_plan.get("max_batch_http") or 0):
        errors.append("plan_exceeds_auth_http_cap")

    auth_usd_cap = auth_doc.get("max_batch_usd")
    plan_usd_cap = frozen_plan.get("max_batch_usd")
    if not isinstance(auth_usd_cap, (int, float)) or isinstance(auth_usd_cap, bool) or auth_usd_cap <= 0:
        errors.append("invalid_auth_max_batch_usd")
    elif plan_usd_cap is None or float(plan_usd_cap) > float(auth_usd_cap):
        errors.append("plan_exceeds_auth_usd_cap")

    return len(errors) == 0, sorted(set(errors))


def deterministic_auth_batch_id(one_time_auth_id: str) -> str:
    digest = hashlib.sha256(one_time_auth_id.strip().encode("utf-8")).hexdigest()[:16]
    return f"w9-6-auth-{digest}"


def resolve_auth_ledger_path() -> Path:
    """Return the stable, trusted persistent ledger path for one-time live authorizations.

    Strictly independent of --output-dir and --state-file so changing output directories,
    omitting --output-dir, or switching --state-file can NEVER reset consumed_auth_ids.
    Supports W9_PILOT_TEST_AUTH_LEDGER_PATH solely for automated test isolation.
    """
    test_override = os.environ.get(ENV_TEST_AUTH_LEDGER, "").strip()
    if test_override:
        return Path(test_override).expanduser().resolve()
    if sys.platform == "win32":
        base = os.environ.get("LOCALAPPDATA") or os.environ.get("APPDATA")
        root = Path(base) if base else (Path.home() / "AppData" / "Local")
        return (root / "pi-tavern" / "w9_pilot_auth_ledger.json").resolve()
    if sys.platform == "darwin":
        return (Path.home() / "Library" / "Application Support" / "pi-tavern" / "w9_pilot_auth_ledger.json").resolve()
    xdg_state = os.environ.get("XDG_STATE_HOME", "").strip()
    root = Path(xdg_state) if xdg_state else (Path.home() / ".local" / "state")
    return (root / "pi-tavern" / "w9_pilot_auth_ledger.json").resolve()


def _read_ledger_file(state_file: Path) -> dict:
    if not state_file.exists():
        return {"batches": {}, "consumed_auth_ids": {}, "revoked_batches": {}}
    data = json.loads(state_file.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError("corrupt_ledger_format:root_not_object")
    for key in ("batches", "consumed_auth_ids", "revoked_batches"):
        val = data.get(key)
        if val is None:
            data[key] = {}
        elif not isinstance(val, dict):
            raise ValueError(f"corrupt_ledger_format:{key}_not_object")
    return data


def _write_ledger_file(state_file: Path, data: dict) -> None:
    state_file.parent.mkdir(parents=True, exist_ok=True)
    tmp = state_file.with_suffix(state_file.suffix + f".tmp.{os.getpid()}.{threading.get_ident()}")
    raw = json.dumps(data, ensure_ascii=False, indent=2).encode("utf-8")
    with open(tmp, "wb") as f:
        f.write(raw)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, state_file)


def _sync_irreversible_revocations(data: dict) -> None:
    """Enforce strictly irreversible revocation across batches, revoked_batches, and consumed_auth_ids."""
    revoked_batches = data.setdefault("revoked_batches", {})
    batches = data.setdefault("batches", {})
    consumed = data.setdefault("consumed_auth_ids", {})
    for bid, b in batches.items():
        if isinstance(b, dict) and b.get("revoked") is True:
            revoked_batches[bid] = True
    for rec in consumed.values():
        if isinstance(rec, dict) and rec.get("revoked") is True:
            bid = str(rec.get("batch_id") or "").strip()
            if bid:
                revoked_batches[bid] = True
    for bid, is_rev in list(revoked_batches.items()):
        if is_rev:
            b = batches.get(bid)
            if isinstance(b, dict):
                b["revoked"] = True
            for rec in consumed.values():
                if isinstance(rec, dict) and rec.get("batch_id") == bid:
                    rec["revoked"] = True


def consume_one_time_authorization(
    state_file: Path,
    frozen_plan: dict,
    auth_doc: dict | None,
    *,
    now_utc: datetime.datetime | None = None,
) -> tuple[bool, list[str], str | None]:
    """Atomically verify and consume one_time_auth_id under a cross-process file lock.

    Guarantees:
    - Concurrent processes or restarts presenting the same one_time_auth_id can succeed
      AT MOST ONCE; every subsequent attempt fails closed with authorization_already_consumed.
    - Persistently binds one_time_auth_id -> deterministic batch_id + plan_sha256 + expires_at.
    - Fails closed if the consumption ledger cannot be read, parsed, locked, or verified.
    """
    ok, errs = verify_live_authorization(frozen_plan, auth_doc, now_utc=now_utc)
    if not ok or not isinstance(auth_doc, dict):
        return False, errs, None

    auth_id = str(auth_doc["one_time_auth_id"]).strip()
    batch_id = deterministic_auth_batch_id(auth_id)
    try:
        state_file = Path(state_file).resolve()
        lock_path = state_file.with_suffix(state_file.suffix + ".lock")
        with _cross_process_file_lock(lock_path):
            data = _read_ledger_file(state_file)
            _sync_irreversible_revocations(data)
            consumed = data["consumed_auth_ids"]
            if auth_id in consumed:
                return False, ["authorization_already_consumed"], None
            if data["revoked_batches"].get(batch_id) is True:
                return False, ["authorization_revoked"], None
            existing_batch = data["batches"].get(batch_id)
            if isinstance(existing_batch, dict) and existing_batch.get("revoked") is True:
                return False, ["authorization_revoked"], None
            now_dt = now_utc or datetime.datetime.now(datetime.timezone.utc)
            consumed[auth_id] = {
                "one_time_auth_id": auth_id,
                "batch_id": batch_id,
                "plan_sha256": frozen_plan["plan_sha256"],
                "expires_at": str(auth_doc.get("expires_at") or ""),
                "revoked": False,
                "consumed_at": now_dt.isoformat(),
            }
            _write_ledger_file(state_file, data)
    except Exception as exc:
        return False, [f"auth_ledger_unavailable:{type(exc).__name__}"], None
    return True, [], batch_id


def revoke_persisted_batch(state_file: Path, batch_id: str) -> None:
    """Persistently and irreversibly mark a batch (and any bound auth record) as revoked under file lock."""
    state_file = Path(state_file).resolve()
    lock_path = state_file.with_suffix(state_file.suffix + ".lock")
    with _cross_process_file_lock(lock_path):
        data = _read_ledger_file(state_file)
        data["revoked_batches"][batch_id] = True
        b = data["batches"].get(batch_id)
        if isinstance(b, dict):
            b["revoked"] = True
        for rec in data["consumed_auth_ids"].values():
            if isinstance(rec, dict) and rec.get("batch_id") == batch_id:
                rec["revoked"] = True
        _sync_irreversible_revocations(data)
        _write_ledger_file(state_file, data)


class _ThreadingHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True


class CrossProcessMeterServer:
    """Trusted cross-process loopback HTTP metering server for W9-6."""

    def __init__(self, *, token: str | None = None, state_file: Path | None = None):
        self.token = token or secrets.token_hex(24)
        self.state_file = Path(state_file).resolve() if state_file else None
        self.lock = threading.Lock()
        self._mem_state: dict = {"batches": {}, "consumed_auth_ids": {}, "revoked_batches": {}}
        self.batches: dict[str, dict] = self._mem_state["batches"]
        self.closed = False
        self.port = synth.free_port()
        self.url = f"http://{synth.HOST}:{self.port}"
        if self.state_file and self.state_file.exists():
            with self._with_state_locked(write=False):
                pass
        self._httpd: _ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    @contextlib.contextmanager
    def _with_state_locked(self, *, write: bool = False):
        """Atomic cross-process read-validate-mutate-write under thread lock + file lock.

        When state_file is configured, ALWAYS reads the latest state from disk before
        validation/mutation and writes back atomically before releasing the lock,
        enforcing strictly irreversible revocation and never overwriting other batches
        or fields with stale in-memory snapshots.
        """
        with self.lock:
            if self.state_file is None:
                _sync_irreversible_revocations(self._mem_state)
                yield self._mem_state
                _sync_irreversible_revocations(self._mem_state)
                self.batches = self._mem_state["batches"]
                return

            lock_path = self.state_file.with_suffix(self.state_file.suffix + ".lock")
            with _cross_process_file_lock(lock_path):
                data = _read_ledger_file(self.state_file)
                _sync_irreversible_revocations(data)
                revoked_before = {
                    bid for bid, is_rev in data["revoked_batches"].items() if is_rev
                }
                for bid, b in data["batches"].items():
                    if isinstance(b, dict) and b.get("revoked") is True:
                        revoked_before.add(bid)
                yield data
                # Strictly irreversible revocation: never allow any previously revoked
                # batch to revert back to revoked=False.
                for bid in revoked_before:
                    data["revoked_batches"][bid] = True
                _sync_irreversible_revocations(data)
                if write:
                    _write_ledger_file(self.state_file, data)
                self.batches = data["batches"]

    def register_batch(
        self,
        *,
        batch_id: str,
        pricing_mode: str,
        max_batch_http: int,
        max_batch_usd: float | None,
        plan_sha256: str = "",
        max_batch_in_tokens: int = 0,
        max_batch_out_tokens: int = 0,
        expires_at: str | None = None,
    ) -> None:
        with self._with_state_locked(write=True) as data:
            batches = data["batches"]
            if batch_id in batches:
                existing = batches[batch_id]
                # Never reset used counters or revocation on restart; fail closed if frozen config drifted.
                if (
                    existing.get("pricing_mode") != pricing_mode
                    or int(existing.get("max_batch_http") or 0) != int(max_batch_http)
                    or (existing.get("max_batch_usd") is not None and max_batch_usd is not None and abs(float(existing["max_batch_usd"]) - float(max_batch_usd)) > 1e-12)
                    or (plan_sha256 and existing.get("plan_hash") and existing.get("plan_hash") != plan_sha256)
                ):
                    raise ValueError(f"persistent_batch_config_mismatch:{batch_id}")
                existing.setdefault("tool_returns", [])
                existing.setdefault("thinking_tokens", 0)
                return
            is_revoked = bool(data["revoked_batches"].get(batch_id, False))
            batches[batch_id] = {
                "batch_id": batch_id,
                "pricing_mode": pricing_mode,
                "plan_hash": plan_sha256,
                "expires_at": expires_at or "",
                "revoked": is_revoked,
                "max_batch_http": int(max_batch_http),
                "max_batch_usd": float(max_batch_usd) if max_batch_usd is not None else None,
                "max_batch_in_tokens": int(max_batch_in_tokens),
                "max_batch_out_tokens": int(max_batch_out_tokens),
                "reserved_http": 0,
                "settled_count": 0,
                "duplicate_settle_calls": 0,
                "failed_count": 0,
                "denied_count": 0,
                "pending_reserved_usd": 0.0,
                "settled_usd": 0.0,
                "held_unknown_usd": 0.0,
                "input_tokens": 0,
                "output_tokens": 0,
                "thinking_tokens": 0,
                "held_input_tokens": 0,
                "held_output_tokens": 0,
                "pending_input_tokens": 0,
                "pending_output_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "next_seq": 0,
                "reservations": {},
                "tool_returns": [],
            }

    def revoke_batch(self, batch_id: str) -> None:
        with self._with_state_locked(write=True) as data:
            data["revoked_batches"][batch_id] = True
            b = data["batches"].get(batch_id)
            if isinstance(b, dict):
                b["revoked"] = True
            for rec in data["consumed_auth_ids"].values():
                if isinstance(rec, dict) and rec.get("batch_id") == batch_id:
                    rec["revoked"] = True

    def snapshot(self, batch_id: str) -> dict | None:
        with self._with_state_locked(write=False) as data:
            b = data["batches"].get(batch_id)
            if b is None:
                return None
            return {k: v for k, v in b.items() if k not in ("reservations", "next_seq", "tool_returns")}

    def tool_returns(self, batch_id: str, turn_id: str | None = None) -> list[dict]:
        with self._with_state_locked(write=False) as data:
            b = data["batches"].get(batch_id)
            if b is None:
                return []
            items = list(b.get("tool_returns") or [])
            if turn_id is not None:
                return [dict(r) for r in items if r.get("turn_id") == turn_id]
            return [dict(r) for r in items]

    def _check_batch_live_locked(self, b: dict, *, data: dict | None = None, now_utc: datetime.datetime | None = None) -> tuple[bool, str]:
        bid = str(b.get("batch_id") or "")
        if b.get("revoked") is True:
            return False, "batch_revoked"
        if data is not None and bid:
            if data.get("revoked_batches", {}).get(bid) is True:
                b["revoked"] = True
                return False, "batch_revoked"
            for rec in data.get("consumed_auth_ids", {}).values():
                if isinstance(rec, dict) and rec.get("batch_id") == bid and rec.get("revoked") is True:
                    b["revoked"] = True
                    return False, "batch_revoked"
        exp_raw = str(b.get("expires_at") or "").strip()
        if exp_raw:
            exp_dt = _parse_iso_utc(exp_raw)
            if exp_dt is None:
                return False, "invalid_batch_expires_at"
            now_dt = now_utc or datetime.datetime.now(datetime.timezone.utc)
            if exp_dt <= now_dt:
                return False, "authorization_expired"
        return True, "ok"

    def is_batch_active(self, batch_id: str, *, now_utc: datetime.datetime | None = None) -> tuple[bool, str]:
        try:
            with self._with_state_locked(write=False) as data:
                if self.closed:
                    return False, "meter_unreachable"
                b = data["batches"].get(batch_id)
                if b is None:
                    return False, "unknown_batch_id"
                return self._check_batch_live_locked(b, data=data, now_utc=now_utc)
        except Exception as exc:
            return False, f"ledger_error:{type(exc).__name__}"

    def claim_forward_reservation(
        self,
        batch_id: str,
        *,
        turn_id: str = "",
        reservation_id: str = "",
        path: str = "",
        model: str = "",
        max_output_tokens: int | None = None,
        raw_req_bytes: int = 0,
        frozen_plan: dict | None = None,
        now_utc: datetime.datetime | None = None,
    ) -> tuple[bool, str, str | None]:
        """Atomically verify & consume a per-packet reservation BEFORE gateway forwarding."""
        try:
            with self._with_state_locked(write=True) as data:
                if self.closed:
                    return False, "meter_unreachable", None
                b = data["batches"].get(batch_id)
                if b is None:
                    return False, "unknown_batch_id", None
                ok_live, live_reason = self._check_batch_live_locked(b, data=data, now_utc=now_utc)
                if not ok_live:
                    b["denied_count"] += 1
                    return False, live_reason, None

                if frozen_plan is not None:
                    plan_hash = str(frozen_plan.get("plan_sha256") or "")
                    if plan_hash and b.get("plan_hash") and b["plan_hash"] != plan_hash:
                        b["denied_count"] += 1
                        return False, "plan_sha256_mismatch", None
                    want_proto = str(frozen_plan.get("protocol") or "")
                    want_runtime = str(frozen_plan.get("runtime_path_kind") or "")
                    want_model = str(frozen_plan.get("model_version") or "")
                    if not is_supported_protocol_runtime(want_proto, want_runtime):
                        b["denied_count"] += 1
                        return False, f"unsupported_protocol_runtime_pair:{want_proto}:{want_runtime}", None
                    if not path_matches_protocol(want_proto, path, model_version=want_model):
                        b["denied_count"] += 1
                        return False, f"disallowed_protocol_path:{path}", None
                    if want_model and model != want_model:
                        b["denied_count"] += 1
                        return False, f"frozen_model_mismatch:got={model},want={want_model}", None
                    bound = frozen_plan.get("request_upper_bound") or {}
                    bound_out = bound.get("max_output_tokens")
                    bound_in = bound.get("max_input_tokens")
                    if (
                        not isinstance(bound_out, int)
                        or bound_out <= 0
                        or not isinstance(max_output_tokens, int)
                        or isinstance(max_output_tokens, bool)
                        or max_output_tokens <= 0
                        or max_output_tokens > bound_out
                    ):
                        b["denied_count"] += 1
                        return False, f"frozen_output_limit_violation:got={max_output_tokens},bound={bound_out}", None
                    if (
                        not isinstance(bound_in, int)
                        or bound_in <= 0
                        or raw_req_bytes <= 0
                        or raw_req_bytes > bound_in
                    ):
                        b["denied_count"] += 1
                        return False, f"frozen_input_payload_bound_violation:bytes={raw_req_bytes},bound={bound_in}", None

                reservations = b["reservations"]
                if reservation_id:
                    resv = reservations.get(reservation_id)
                    if resv is None:
                        b["denied_count"] += 1
                        return False, "unknown_reservation_id", None
                    if turn_id and resv.get("turn_id") and resv["turn_id"] != turn_id:
                        b["denied_count"] += 1
                        return False, f"reservation_turn_mismatch:got={turn_id},want={resv['turn_id']}", None
                    if resv.get("gateway_consumed"):
                        b["denied_count"] += 1
                        return False, "duplicate_reservation_use", None
                    if resv.get("settled"):
                        b["denied_count"] += 1
                        return False, "reservation_already_settled", None
                    resv["gateway_consumed"] = True
                    return True, "ok", reservation_id

                # Bundled Pi path (no custom reservation header): match earliest unconsumed,
                # unsettled reservation for this batch (and turn_id when specified).
                for rid, resv in reservations.items():
                    if resv.get("gateway_consumed") or resv.get("settled"):
                        continue
                    if turn_id and resv.get("turn_id") and resv["turn_id"] != turn_id:
                        continue
                    resv["gateway_consumed"] = True
                    return True, "ok", rid

                b["denied_count"] += 1
                return False, "missing_active_reservation", None
        except Exception as exc:
            return False, f"ledger_error:{type(exc).__name__}", None

    def start(self) -> "CrossProcessMeterServer":
        owner = self
        self.closed = False

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def _send(self, code: int, obj: dict):
                raw = json.dumps(obj, ensure_ascii=False).encode("utf-8")
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def _auth(self) -> bool:
                tok = self.headers.get(HEADER_METER_TOKEN, "")
                return hmac.compare_digest(tok, owner.token)

            def do_GET(self):
                if not self._auth():
                    self._send(403, {"ok": False, "reason": "unauthorized"})
                    return
                parsed = urllib.parse.urlparse(self.path)
                if parsed.path != "/w9-meter/status":
                    self._send(404, {"ok": False, "reason": "not_found"})
                    return
                qs = urllib.parse.parse_qs(parsed.query)
                bid = (qs.get("batch_id") or [""])[0]
                snap = owner.snapshot(bid)
                if snap is None:
                    self._send(404, {"ok": False, "reason": "unknown_batch_id"})
                    return
                self._send(200, {"ok": True, "snapshot": snap})

            def do_POST(self):
                if not self._auth():
                    self._send(403, {"ok": False, "reason": "unauthorized"})
                    return
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw = self.rfile.read(length)
                try:
                    req = json.loads(raw.decode("utf-8"))
                except Exception:
                    self._send(400, {"ok": False, "reason": "invalid_json"})
                    return
                path = self.path.split("?", 1)[0]
                if path == "/w9-meter/revoke":
                    bid = str(req.get("batch_id") or "").strip()
                    owner.revoke_batch(bid)
                    self._send(200, {"ok": True})
                    return
                if path == "/w9-meter/reserve":
                    code, resp = owner._handle_reserve(req)
                    self._send(code, resp)
                    return
                if path == "/w9-meter/settle":
                    code, resp = owner._handle_settle(req)
                    self._send(code, resp)
                    return
                if path == "/w9-meter/tool-return":
                    code, resp = owner._handle_tool_return(req)
                    self._send(code, resp)
                    return
                self._send(404, {"ok": False, "reason": "not_found"})

        self._httpd = _ThreadingHTTPServer((synth.HOST, self.port), Handler)
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()
        return self

    def close(self) -> None:
        with self.lock:
            self.closed = True
        if self._httpd is not None:
            self._httpd.shutdown()
            self._httpd.server_close()
            self._httpd = None
        if self._thread is not None:
            self._thread.join(timeout=5)
            self._thread = None

    def __enter__(self) -> "CrossProcessMeterServer":
        return self.start()

    def __exit__(self, *exc) -> None:
        self.close()

    def _handle_tool_return(self, req: dict) -> tuple[int, dict]:
        bid = str(req.get("batch_id") or "")
        try:
            with self._with_state_locked(write=True) as data:
                b = data["batches"].get(bid)
                if b is None:
                    return 404, {"ok": False, "reason": "unknown_batch_id"}
                b.setdefault("tool_returns", []).append({
                    "batch_id": bid,
                    "turn_id": str(req.get("turn_id") or ""),
                    "step": int(req.get("step") or 0),
                    "call_id": str(req.get("call_id") or ""),
                    "tool_name": str(req.get("tool_name") or ""),
                    "output": str(req.get("output") or ""),
                })
                return 200, {"ok": True}
        except Exception as exc:
            return 503, {"ok": False, "reason": f"ledger_error:{type(exc).__name__}"}

    def _handle_reserve(self, req: dict) -> tuple[int, dict]:
        bid = str(req.get("batch_id") or "")
        try:
            with self._with_state_locked(write=True) as data:
                b = data["batches"].get(bid)
                if b is None:
                    return 404, {"ok": False, "reason": "unknown_batch_id"}
                ok_live, live_reason = self._check_batch_live_locked(b, data=data)
                if not ok_live:
                    b["denied_count"] += 1
                    return 403, {"ok": False, "reason": live_reason}
                req_mode = str(req.get("pricing_mode") or PRICING_MODE_SYNTHETIC)
                if req_mode != b["pricing_mode"]:
                    b["denied_count"] += 1
                    return 403, {"ok": False, "reason": f"pricing_mode_mismatch:{req_mode}!={b['pricing_mode']}"}
                if b["reserved_http"] + 1 > b["max_batch_http"]:
                    b["denied_count"] += 1
                    return 429, {"ok": False, "reason": f"batch_http_exhausted:{b['reserved_http']}/{b['max_batch_http']}"}

                in_up = int(req.get("in_upper_tokens") or 0)
                out_up = int(req.get("out_upper_tokens") or 0)
                cost_up = float(req.get("cost_upper_usd") or 0.0)
                has_cost = bool(req.get("has_cost", False))

                if b["max_batch_in_tokens"] > 0:
                    comm_in = b["input_tokens"] + b["held_input_tokens"] + b["pending_input_tokens"]
                    if comm_in + in_up > b["max_batch_in_tokens"] or comm_in >= b["max_batch_in_tokens"]:
                        b["denied_count"] += 1
                        return 429, {"ok": False, "reason": "batch_input_tokens_exhausted"}
                if b["max_batch_out_tokens"] > 0:
                    comm_out = b["output_tokens"] + b["held_output_tokens"] + b["pending_output_tokens"]
                    if comm_out + out_up > b["max_batch_out_tokens"] or comm_out >= b["max_batch_out_tokens"]:
                        b["denied_count"] += 1
                        return 429, {"ok": False, "reason": "batch_output_tokens_exhausted"}
                if b["max_batch_usd"] is not None:
                    if not has_cost or math.isnan(cost_up) or math.isinf(cost_up) or cost_up < 0:
                        b["denied_count"] += 1
                        return 400, {"ok": False, "reason": "missing_or_invalid_cost_upper"}
                    comm_usd = b["settled_usd"] + b["held_unknown_usd"] + b["pending_reserved_usd"]
                    if comm_usd + cost_up > float(b["max_batch_usd"]) + 1e-12:
                        b["denied_count"] += 1
                        return 429, {"ok": False, "reason": f"batch_usd_exhausted:{comm_usd:.6f}+{cost_up:.6f}/{b['max_batch_usd']:.6f}"}

                b["next_seq"] += 1
                resv_id = f"{bid}-r{b['next_seq']:04d}"
                b["reserved_http"] += 1
                b["pending_input_tokens"] += in_up
                b["pending_output_tokens"] += out_up
                if has_cost:
                    b["pending_reserved_usd"] += cost_up
                b["reservations"][resv_id] = {
                    "turn_id": str(req.get("turn_id") or ""),
                    "protocol": str(req.get("protocol") or ""),
                    "model": str(req.get("model") or ""),
                    "raw_payload_bytes": int(req.get("raw_payload_bytes") or 0),
                    "declared_max_out": int(req.get("declared_max_out") or 0),
                    "in_upper": in_up,
                    "out_upper": out_up,
                    "cost_upper": cost_up,
                    "has_cost": has_cost,
                    "gateway_consumed": False,
                    "settled": False,
                }
                return 200, {"ok": True, "reservation_id": resv_id}
        except Exception as exc:
            return 503, {"ok": False, "reason": f"ledger_error:{type(exc).__name__}"}

    def _handle_settle(self, req: dict) -> tuple[int, dict]:
        bid = str(req.get("batch_id") or "")
        resv_id = str(req.get("reservation_id") or "")
        try:
            with self._with_state_locked(write=True) as data:
                b = data["batches"].get(bid)
                if b is None:
                    return 404, {"ok": False, "reason": "unknown_batch_id"}
                r = b["reservations"].get(resv_id)
                if r is None:
                    return 404, {"ok": False, "reason": "unknown_reservation_id"}
                if r["settled"]:
                    b["duplicate_settle_calls"] += 1
                    return 200, {"ok": True, "idempotent": True}
                r["settled"] = True
                b["settled_count"] += 1
                if req.get("failed"):
                    b["failed_count"] += 1
                b["pending_input_tokens"] = max(0, b["pending_input_tokens"] - r["in_upper"])
                b["pending_output_tokens"] = max(0, b["pending_output_tokens"] - r["out_upper"])
                if req.get("has_input"):
                    b["input_tokens"] += int(req.get("input_tokens") or 0)
                else:
                    b["held_input_tokens"] += r["in_upper"]
                if req.get("has_output"):
                    b["output_tokens"] += int(req.get("output_tokens") or 0)
                else:
                    b["held_output_tokens"] += r["out_upper"]
                if req.get("has_cache_read") and int(req.get("cache_read_tokens") or 0) > 0:
                    b["cache_read_tokens"] += int(req.get("cache_read_tokens") or 0)
                if req.get("has_cache_write") and int(req.get("cache_write_tokens") or 0) > 0:
                    b["cache_write_tokens"] += int(req.get("cache_write_tokens") or 0)
                if req.get("has_thinking") and int(req.get("thinking_tokens") or 0) > 0:
                    b["thinking_tokens"] = int(b.get("thinking_tokens") or 0) + int(req.get("thinking_tokens") or 0)
                if r["has_cost"]:
                    b["pending_reserved_usd"] = max(0.0, b["pending_reserved_usd"] - r["cost_upper"])
                    settled_usd = float(req.get("settled_usd") or 0.0)
                    held_usd = float(req.get("held_usd") or 0.0)
                    if settled_usd > 0:
                        b["settled_usd"] += settled_usd
                    if held_usd > 0:
                        b["held_unknown_usd"] += held_usd
                    elif (bool(req.get("failed")) or bool(req.get("has_unknown"))) and settled_usd <= 0:
                        b["held_unknown_usd"] += float(r["cost_upper"])
                return 200, {"ok": True}
        except Exception as exc:
            return 503, {"ok": False, "reason": f"ledger_error:{type(exc).__name__}"}


def _extract_sse_text_delta(line: str, protocol: str | None = None) -> str:
    """Return non-empty visible assistant text delta from a single SSE data line, or empty string.

    Strictly ignores thinking/reasoning/tool-argument deltas across all 4 protocols.
    """
    s = line.strip()
    if not s.startswith("data:"):
        return ""
    payload_str = s[5:].strip()
    if not payload_str or payload_str == "[DONE]":
        return ""
    try:
        obj = json.loads(payload_str)
    except Exception:
        return ""
    if not isinstance(obj, dict):
        return ""
    if protocol in (None, "openai-responses") and obj.get("type") == "response.output_text.delta":
        delta = obj.get("delta")
        if isinstance(delta, str) and delta:
            return delta
        return ""
    if protocol in (None, "anthropic-messages") and obj.get("type") == "content_block_delta":
        delta = obj.get("delta")
        if isinstance(delta, dict) and delta.get("type") == "text_delta":
            txt = delta.get("text")
            if isinstance(txt, str) and txt:
                return txt
        return ""
    if protocol in (None, "google-generative-ai") and isinstance(obj.get("candidates"), list):
        for cand in obj.get("candidates") or []:
            if not isinstance(cand, dict):
                continue
            content = cand.get("content")
            if not isinstance(content, dict):
                continue
            for part in content.get("parts") or []:
                if not isinstance(part, dict):
                    continue
                if part.get("thought") is True:
                    continue
                txt = part.get("text")
                if isinstance(txt, str) and txt:
                    return txt
        if protocol == "google-generative-ai":
            return ""
    if protocol in (None, "openai-completions"):
        for ch in obj.get("choices") or []:
            if not isinstance(ch, dict):
                continue
            delta = ch.get("delta")
            if isinstance(delta, dict):
                content = delta.get("content")
                if isinstance(content, str) and content:
                    return content
    return ""


def _infer_protocol_from_path(path: str) -> str:
    clean = str(path or "").split("?", 1)[0]
    if clean == "/v1/chat/completions":
        return "openai-completions"
    if clean == "/v1/responses":
        return "openai-responses"
    if clean == "/v1/messages":
        return "anthropic-messages"
    if _extract_gemini_model_from_path(clean):
        return "google-generative-ai"
    return ""


def _extract_request_model(path: str, req_json: dict) -> str:
    gem_model = _extract_gemini_model_from_path(path)
    if gem_model:
        return gem_model
    if isinstance(req_json, dict):
        return str(req_json.get("model") or "")
    return ""


def _extract_request_output_limit(path: str, req_json: dict) -> int | None:
    if not isinstance(req_json, dict):
        return None
    clean = str(path or "").split("?", 1)[0]
    if _extract_gemini_model_from_path(clean):
        gen_cfg = req_json.get("generationConfig")
        if isinstance(gen_cfg, dict):
            v = gen_cfg.get("maxOutputTokens")
            return v if isinstance(v, int) and not isinstance(v, bool) else None
        return None
    if clean == "/v1/responses":
        v = req_json.get("max_output_tokens")
        return v if isinstance(v, int) and not isinstance(v, bool) else None
    if clean == "/v1/messages":
        v = req_json.get("max_tokens")
        return v if isinstance(v, int) and not isinstance(v, bool) else None
    for k in ("max_tokens", "max_completion_tokens"):
        v = req_json.get(k)
        if isinstance(v, int) and not isinstance(v, bool):
            return v
    return None


def _sanitize_forward_query(raw_query: str) -> str:
    """Preserve non-secret query parameters (such as alt=sse) while stripping any key=."""
    if not raw_query:
        return ""
    pairs = urllib.parse.parse_qsl(raw_query, keep_blank_values=True)
    kept = [(k, v) for k, v in pairs if k.lower() != "key"]
    return urllib.parse.urlencode(kept)


class PilotUpstreamGateway:
    """Loopback reverse-proxy/inspector shared by rehearsal & live modes.

    Swaps ONLY the terminal upstream URL & credential injection.
    Verifies an active, unconsumed per-packet reservation and frozen payload bounds
    BEFORE every forward. Never follows redirects, never auto-downgrades, and never
    double-settles the meter.
    """

    def __init__(
        self,
        *,
        target_base_url: str,
        batch_id: str,
        meter: CrossProcessMeterServer,
        api_key: str = "sk-rehearsal-synthetic",
        allowed_paths: tuple[str, ...] = ("/v1/chat/completions",),
        frozen_plan: dict | None = None,
        require_reservation: bool = True,
    ):
        self.target_base_url = target_base_url.rstrip("/")
        self.batch_id = batch_id
        self.meter = meter
        self._api_key = api_key
        self.allowed_paths = allowed_paths
        self.frozen_plan = frozen_plan
        self.require_reservation = require_reservation
        self.port = synth.free_port()
        self.url = f"http://{synth.HOST}:{self.port}"
        self.lock = threading.Lock()
        self.records: list[dict] = []
        self.blocked_records: list[dict] = []
        self.active_turn_id: str = ""
        self.cancelled = False
        self._httpd: _ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    def set_active_turn(self, turn_id: str) -> None:
        with self.lock:
            self.active_turn_id = turn_id

    def reset_records(self) -> None:
        with self.lock:
            self.records.clear()
            self.blocked_records.clear()

    def snapshot_records(self) -> list[dict]:
        with self.lock:
            return list(self.records)

    def snapshot_blocked_records(self) -> list[dict]:
        with self.lock:
            return list(self.blocked_records)

    def cancel(self) -> None:
        with self.lock:
            self.cancelled = True

    def start(self) -> "PilotUpstreamGateway":
        gw = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def _send_json_err(self, code: int, reason: str, *, path: str = "", method: str = ""):
                with gw.lock:
                    gw.blocked_records.append({
                        "method": method,
                        "path": path,
                        "status": code,
                        "reason": reason,
                        "timestamp_ms": int(time.time() * 1000),
                    })
                raw = json.dumps({"error": {"message": reason, "type": "w9_gateway_blocked"}}, ensure_ascii=False).encode("utf-8")
                self.close_connection = True
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.send_header("Connection", "close")
                self.end_headers()
                self.wfile.write(raw)
                self.wfile.flush()

            def do_GET(self):
                self._forward("GET")

            def do_POST(self):
                self._forward("POST")

            def _forward(self, method: str):
                parsed_in = urllib.parse.urlsplit(self.path)
                path = parsed_in.path
                safe_query = _sanitize_forward_query(parsed_in.query)
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw_req = self.rfile.read(length) if length > 0 else b""
                if path not in gw.allowed_paths:
                    self._send_json_err(403, f"disallowed_path:{path}", path=path, method=method)
                    return
                with gw.lock:
                    is_cancelled = gw.cancelled
                    active_turn = gw.active_turn_id
                if is_cancelled:
                    self._send_json_err(499, "gateway_cancelled", path=path, method=method)
                    return

                try:
                    req_json = json.loads(raw_req.decode("utf-8")) if raw_req else {}
                except Exception:
                    req_json = {}

                resv_hdr = str(self.headers.get(HEADER_RESERVATION_ID) or "").strip()
                req_model = _extract_request_model(path, req_json)
                req_max_out = _extract_request_output_limit(path, req_json)
                active_protocol = (
                    str(gw.frozen_plan.get("protocol") or "")
                    if isinstance(gw.frozen_plan, dict)
                    else _infer_protocol_from_path(path)
                )

                if gw.require_reservation:
                    ok_claim, claim_reason, claimed_resv_id = gw.meter.claim_forward_reservation(
                        gw.batch_id,
                        turn_id=active_turn,
                        reservation_id=resv_hdr,
                        path=path,
                        model=req_model,
                        max_output_tokens=req_max_out,
                        raw_req_bytes=len(raw_req),
                        frozen_plan=gw.frozen_plan,
                    )
                    if not ok_claim:
                        self._send_json_err(403, f"reservation_denied:{claim_reason}", path=path, method=method)
                        return
                else:
                    claimed_resv_id = None
                    active, reason = gw.meter.is_batch_active(gw.batch_id)
                    if not active:
                        self._send_json_err(403, f"meter_inactive:{reason}", path=path, method=method)
                        return

                target = urllib.parse.urlparse(gw.target_base_url)
                if target.scheme not in ("http", "https") or not target.hostname:
                    self._send_json_err(400, "invalid_target_url", path=path, method=method)
                    return

                conn_cls = http.client.HTTPSConnection if target.scheme == "https" else http.client.HTTPConnection
                port = target.port or (443 if target.scheme == "https" else 80)
                base_path = target.path.rstrip("/")
                if base_path.endswith("/v1beta") and path.startswith("/v1beta"):
                    forward_path = base_path[:-7] + path
                elif base_path.endswith("/v1") and path.startswith("/v1"):
                    forward_path = base_path[:-3] + path
                else:
                    forward_path = base_path + path
                if safe_query:
                    forward_path = f"{forward_path}?{safe_query}"

                # Never forward internal X-Pi-Tavern-W9-* headers to terminal upstream.
                fwd_headers = {
                    "Content-Type": self.headers.get("Content-Type", "application/json"),
                    "Accept": self.headers.get("Accept", "*/*"),
                }
                if active_protocol == "google-generative-ai":
                    fwd_headers["x-goog-api-key"] = gw._api_key
                elif active_protocol == "anthropic-messages":
                    fwd_headers["x-api-key"] = gw._api_key
                    fwd_headers["anthropic-version"] = self.headers.get("anthropic-version", "2023-06-01")
                    anth_beta = self.headers.get("anthropic-beta")
                    if anth_beta:
                        fwd_headers["anthropic-beta"] = anth_beta
                else:
                    fwd_headers["Authorization"] = f"Bearer {gw._api_key}"

                t0 = time.monotonic()
                ttfb_ms: float | None = None
                first_text_delta_ms: float | None = None
                resp_chunks: list[bytes] = []
                utf8_dec = codecs.getincrementaldecoder("utf-8")(errors="replace")
                sse_line_buf = ""
                status = 502
                err_reason = ""
                conn = conn_cls(target.hostname, port, timeout=60)
                try:
                    conn.request(method, forward_path, body=raw_req if method == "POST" else None, headers=fwd_headers)
                    up_resp = conn.getresponse()
                    status = up_resp.status
                    # Strictly block ALL 3xx redirects (never follow redirects!).
                    if 300 <= status < 400:
                        err_reason = f"redirect_blocked:http_{status}"
                        self._send_json_err(502, err_reason, path=path, method=method)
                        return

                    self.close_connection = True
                    self.send_response(status)
                    ct = up_resp.getheader("Content-Type", "application/octet-stream")
                    self.send_header("Content-Type", ct)
                    self.send_header("Connection", "close")
                    self.end_headers()
                    # Use read1(4096) for immediate unbuffered incremental streaming on BOTH
                    # chunked and non-chunked HTTP/1.1 streams so short SSE frames flush
                    # immediately without waiting for 4096 bytes or EOF.
                    while True:
                        chunk = up_resp.read1(4096)
                        if not chunk:
                            break
                        now_ms = round((time.monotonic() - t0) * 1000.0, 2)
                        if ttfb_ms is None:
                            ttfb_ms = now_ms
                        resp_chunks.append(chunk)
                        self.wfile.write(chunk)
                        self.wfile.flush()
                        if first_text_delta_ms is None:
                            sse_line_buf += utf8_dec.decode(chunk, final=False)
                            while "\n" in sse_line_buf:
                                line, sse_line_buf = sse_line_buf.split("\n", 1)
                                if _extract_sse_text_delta(line, protocol=active_protocol or None):
                                    first_text_delta_ms = now_ms
                                    break
                    if first_text_delta_ms is None:
                        tail = sse_line_buf + utf8_dec.decode(b"", final=True)
                        for line in tail.splitlines():
                            if _extract_sse_text_delta(line, protocol=active_protocol or None):
                                first_text_delta_ms = round((time.monotonic() - t0) * 1000.0, 2)
                                break
                except Exception as exc:
                    err_reason = f"upstream_error:{type(exc).__name__}"
                    if not resp_chunks:
                        try:
                            self._send_json_err(502, err_reason, path=path, method=method)
                        except Exception:
                            pass
                finally:
                    try:
                        conn.close()
                    except Exception:
                        pass
                    total_ms = round((time.monotonic() - t0) * 1000.0, 2)
                    raw_resp = b"".join(resp_chunks)
                    with gw.lock:
                        gw.records.append({
                            "index": len(gw.records),
                            "method": method,
                            "path": path,
                            "status": status,
                            "reservation_id": claimed_resv_id,
                            "forwarded": True,
                            "raw_req_bytes": len(raw_req),
                            "request_body": req_json,
                            "raw_resp_text": raw_resp.decode("utf-8", errors="replace"),
                            "ttfb_ms": ttfb_ms,
                            "first_text_delta_ms": first_text_delta_ms,
                            "ttft_ms": first_text_delta_ms,
                            "total_ms": total_ms,
                            "error": err_reason,
                            "timestamp_ms": int(time.time() * 1000),
                        })

        self._httpd = _ThreadingHTTPServer((synth.HOST, self.port), Handler)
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

    def __enter__(self) -> "PilotUpstreamGateway":
        return self.start()

    def __exit__(self, *exc) -> None:
        self.close()
