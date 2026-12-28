#!/usr/bin/env python3
"""Cross-process batch meter, frozen plan/authorization gate, and loopback gateway for W9-6.

Provides:
1. FrozenPlan builder + SHA-256 fingerprint + one-time maintainer authorization verifier
   (strictly bound to exact plan hash, expiry, revocation, non-synthetic live pricing per
   docs/AGENTIC_RECALL_REVIEW.md §3.3).
2. Trusted cross-process loopback HTTP metering server implementing:
   - POST /w9-meter/reserve
   - POST /w9-meter/settle
   - POST /w9-meter/revoke
   - GET  /w9-meter/status
   with optional file-backed state so restarting or spawning multiple independent
   pi-tavern processes cannot reset batch totals. Never auto-opens unknown batches.
3. Local loopback upstream gateway/inspector that sits between pi-tavern and the
   terminal upstream (rehearsal mock OR approved live endpoint):
   - Enforces exact approved target URL, blocks all 3xx redirects, forbids auto-downgrade.
   - Injects real operator credentials ONLY on the outbound leg (never via CLI args,
     SQLite, settings, cards, or chat).
   - Captures every outbound HTTP request, response status, TTFT, total latency, and
     raw upstream usage WITHOUT double-reserving or double-settling the batch meter.
"""
from __future__ import annotations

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
import threading
import time
import urllib.parse

import w9_recall_synth as synth

HEADER_METER_TOKEN = "X-Pi-Tavern-W9-Meter-Token"
PRICING_MODE_SYNTHETIC = "synthetic_rehearsal"
PRICING_MODE_LIVE = "live_authorized"

PILOT_MAX_QUESTION_HTTP = 4
PILOT_MAX_BATCH_HTTP = 60
PILOT_TURNS_TOTAL = 15  # 5 questions x 3 groups x 1 run


def compute_provable_per_packet_upper_bound(price: dict, bound: dict) -> tuple[float | None, list[str]]:
    """Compute provable per-packet billing upper bound per AGENTIC_RECALL_REVIEW.md §3.3.6."""
    blockers: list[str] = []
    if not isinstance(price, dict):
        return None, ["missing_pricing_table"]
    if not isinstance(bound, dict):
        return None, ["missing_request_upper_bound"]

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
    if not isinstance(max_in, int) or isinstance(max_in, bool) or max_in <= 0:
        blockers.append("invalid_max_input_tokens")
    if not isinstance(max_out, int) or isinstance(max_out, bool) or max_out <= 0:
        blockers.append("invalid_max_output_tokens")
    if not isinstance(max_prefix, int) or isinstance(max_prefix, bool) or max_prefix < 0:
        blockers.append("invalid_max_prefix_tokens")

    p_in = _req_nonneg(price, "input_per_million_usd")
    p_out = _req_nonneg(price, "output_per_million_usd")
    p_read = _req_nonneg(price, "cache_read_per_million_usd")
    p_write = _req_nonneg(price, "cache_write_per_million_usd")
    p_surcharge = _req_nonneg(price, "surcharge_max_usd")
    if not str(price.get("version") or "").strip():
        blockers.append("missing_pricing_table_version")

    has_media = bool(bound.get("has_inline_media", False))
    media_fee = 0.0
    if has_media:
        mf = _req_nonneg(bound, "media_surcharge_usd")
        if mf is not None:
            media_fee = mf

    if blockers:
        return None, blockers

    assert p_in is not None and p_out is not None and p_read is not None and p_write is not None and p_surcharge is not None
    in_rate = max(p_in, p_read)
    upper = (
        (float(max_in) / 1e6) * in_rate
        + (float(max_out) / 1e6) * p_out
        + (float(max_prefix) / 1e6) * p_write
        + p_surcharge
        + media_fee
    )
    if math.isnan(upper) or math.isinf(upper) or upper < 0:
        return None, ["invalid_computed_upper_bound"]
    return round(upper, 10), []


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
) -> dict:
    """Build a deterministic, reviewable frozen plan with SHA-256 fingerprint and blocker list."""
    blockers: list[str] = []
    if not str(model_version or "").strip():
        blockers.append("missing_model_version")
    if protocol not in ("openai-completions", "openai-responses"):
        blockers.append("missing_or_unsupported_protocol")
    if not str(endpoint or "").strip():
        blockers.append("missing_endpoint")
    if not isinstance(context_window, int) or context_window <= 0:
        blockers.append("missing_context_window")
    if max_question_http <= 0 or max_question_http > PILOT_MAX_QUESTION_HTTP:
        blockers.append("invalid_max_question_http")
    if max_batch_http <= 0 or max_batch_http > PILOT_MAX_BATCH_HTTP:
        blockers.append("invalid_max_batch_http")

    per_packet_upper, cost_blockers = compute_provable_per_packet_upper_bound(pricing_table or {}, upper_bound or {})
    blockers.extend(cost_blockers)

    if max_question_usd is None or not isinstance(max_question_usd, (int, float)) or max_question_usd < 0:
        blockers.append("missing_max_question_usd")
    if max_batch_usd is None or not isinstance(max_batch_usd, (int, float)) or max_batch_usd < 0:
        blockers.append("missing_max_batch_usd")

    if mode == "live":
        if not pricing_table or pricing_table.get("pricing_mode") != PRICING_MODE_LIVE:
            blockers.append("live_requires_live_authorized_pricing_mode")
        if endpoint:
            parsed = urllib.parse.urlparse(endpoint)
            if parsed.scheme not in ("https", "http") or not parsed.hostname:
                blockers.append("invalid_live_endpoint")

    q_fingerprint_payload = [
        {"question_id": q["question_id"], "group_order": q["group_order"]}
        for q in question_order
    ]
    question_set_fingerprint = hashlib.sha256(
        json.dumps(q_fingerprint_payload, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    ).hexdigest()

    worst_case_batch_usd = (
        round(per_packet_upper * max_batch_http, 10) if per_packet_upper is not None else None
    )

    plan_core = {
        "schema_version": "w9-6-frozen-plan-v1",
        "mode": mode,
        "seed": seed,
        "runtime_path_kind": runtime_path_kind,
        "question_set_fingerprint": question_set_fingerprint,
        "question_order": q_fingerprint_payload,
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

    exp_raw = str(auth_doc.get("expires_at") or "").strip()
    if not exp_raw:
        errors.append("missing_expires_at")
    else:
        try:
            exp_dt = datetime.datetime.fromisoformat(exp_raw.replace("Z", "+00:00"))
            if exp_dt.tzinfo is None:
                exp_dt = exp_dt.replace(tzinfo=datetime.timezone.utc)
            now_dt = now_utc or datetime.datetime.now(datetime.timezone.utc)
            if exp_dt <= now_dt:
                errors.append("authorization_expired")
        except Exception:
            errors.append("invalid_expires_at")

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


class _ThreadingHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True


class CrossProcessMeterServer:
    """Trusted cross-process loopback HTTP metering server for W9-6."""

    def __init__(self, *, token: str | None = None, state_file: Path | None = None):
        self.token = token or secrets.token_hex(24)
        self.state_file = Path(state_file).resolve() if state_file else None
        self.lock = threading.Lock()
        self.batches: dict[str, dict] = {}
        self.port = synth.free_port()
        self.url = f"http://{synth.HOST}:{self.port}"
        if self.state_file and self.state_file.exists():
            self._load_state_locked()
        self._httpd: _ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    def _load_state_locked(self) -> None:
        assert self.state_file is not None
        data = json.loads(self.state_file.read_text(encoding="utf-8"))
        if isinstance(data, dict) and isinstance(data.get("batches"), dict):
            self.batches = data["batches"]

    def _save_state_locked(self) -> None:
        if not self.state_file:
            return
        self.state_file.parent.mkdir(parents=True, exist_ok=True)
        tmp = self.state_file.with_suffix(".tmp")
        tmp.write_text(json.dumps({"batches": self.batches}, ensure_ascii=False, indent=2), encoding="utf-8")
        tmp.replace(self.state_file)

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
    ) -> None:
        with self.lock:
            if batch_id in self.batches:
                return
            self.batches[batch_id] = {
                "batch_id": batch_id,
                "pricing_mode": pricing_mode,
                "plan_hash": plan_sha256,
                "revoked": False,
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
                "held_input_tokens": 0,
                "held_output_tokens": 0,
                "pending_input_tokens": 0,
                "pending_output_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "next_seq": 0,
                "reservations": {},
            }
            self._save_state_locked()

    def revoke_batch(self, batch_id: str) -> None:
        with self.lock:
            b = self.batches.get(batch_id)
            if b is not None:
                b["revoked"] = True
                self._save_state_locked()

    def snapshot(self, batch_id: str) -> dict | None:
        with self.lock:
            b = self.batches.get(batch_id)
            if b is None:
                return None
            return {k: v for k, v in b.items() if k not in ("reservations", "next_seq")}

    def is_batch_active(self, batch_id: str) -> tuple[bool, str]:
        with self.lock:
            b = self.batches.get(batch_id)
            if b is None:
                return False, "unknown_batch_id"
            if b["revoked"]:
                return False, "batch_revoked"
            return True, "ok"

    def start(self) -> "CrossProcessMeterServer":
        owner = self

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
                self._send(404, {"ok": False, "reason": "not_found"})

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

    def __enter__(self) -> "CrossProcessMeterServer":
        return self.start()

    def __exit__(self, *exc) -> None:
        self.close()

    def _handle_reserve(self, req: dict) -> tuple[int, dict]:
        bid = str(req.get("batch_id") or "")
        with self.lock:
            b = self.batches.get(bid)
            if b is None:
                return 404, {"ok": False, "reason": "unknown_batch_id"}
            if b["revoked"]:
                b["denied_count"] += 1
                self._save_state_locked()
                return 403, {"ok": False, "reason": "batch_revoked"}
            req_mode = str(req.get("pricing_mode") or PRICING_MODE_SYNTHETIC)
            if req_mode != b["pricing_mode"]:
                b["denied_count"] += 1
                self._save_state_locked()
                return 403, {"ok": False, "reason": f"pricing_mode_mismatch:{req_mode}!={b['pricing_mode']}"}
            if b["reserved_http"] + 1 > b["max_batch_http"]:
                b["denied_count"] += 1
                self._save_state_locked()
                return 429, {"ok": False, "reason": f"batch_http_exhausted:{b['reserved_http']}/{b['max_batch_http']}"}

            in_up = int(req.get("in_upper_tokens") or 0)
            out_up = int(req.get("out_upper_tokens") or 0)
            cost_up = float(req.get("cost_upper_usd") or 0.0)
            has_cost = bool(req.get("has_cost", False))

            if b["max_batch_in_tokens"] > 0:
                comm_in = b["input_tokens"] + b["held_input_tokens"] + b["pending_input_tokens"]
                if comm_in + in_up > b["max_batch_in_tokens"] or comm_in >= b["max_batch_in_tokens"]:
                    b["denied_count"] += 1
                    self._save_state_locked()
                    return 429, {"ok": False, "reason": "batch_input_tokens_exhausted"}
            if b["max_batch_out_tokens"] > 0:
                comm_out = b["output_tokens"] + b["held_output_tokens"] + b["pending_output_tokens"]
                if comm_out + out_up > b["max_batch_out_tokens"] or comm_out >= b["max_batch_out_tokens"]:
                    b["denied_count"] += 1
                    self._save_state_locked()
                    return 429, {"ok": False, "reason": "batch_output_tokens_exhausted"}
            if b["max_batch_usd"] is not None:
                if not has_cost or math.isnan(cost_up) or math.isinf(cost_up) or cost_up < 0:
                    b["denied_count"] += 1
                    self._save_state_locked()
                    return 400, {"ok": False, "reason": "missing_or_invalid_cost_upper"}
                comm_usd = b["settled_usd"] + b["held_unknown_usd"] + b["pending_reserved_usd"]
                if comm_usd + cost_up > float(b["max_batch_usd"]) + 1e-12:
                    b["denied_count"] += 1
                    self._save_state_locked()
                    return 429, {"ok": False, "reason": f"batch_usd_exhausted:{comm_usd:.6f}+{cost_up:.6f}/{b['max_batch_usd']:.6f}"}

            b["next_seq"] += 1
            resv_id = f"{bid}-r{b['next_seq']:04d}"
            b["reserved_http"] += 1
            b["pending_input_tokens"] += in_up
            b["pending_output_tokens"] += out_up
            if has_cost:
                b["pending_reserved_usd"] += cost_up
            b["reservations"][resv_id] = {
                "in_upper": in_up,
                "out_upper": out_up,
                "cost_upper": cost_up,
                "has_cost": has_cost,
                "settled": False,
            }
            self._save_state_locked()
            return 200, {"ok": True, "reservation_id": resv_id}

    def _handle_settle(self, req: dict) -> tuple[int, dict]:
        bid = str(req.get("batch_id") or "")
        resv_id = str(req.get("reservation_id") or "")
        with self.lock:
            b = self.batches.get(bid)
            if b is None:
                return 404, {"ok": False, "reason": "unknown_batch_id"}
            r = b["reservations"].get(resv_id)
            if r is None:
                return 404, {"ok": False, "reason": "unknown_reservation_id"}
            if r["settled"]:
                b["duplicate_settle_calls"] += 1
                self._save_state_locked()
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
            self._save_state_locked()
            return 200, {"ok": True}


class PilotUpstreamGateway:
    """Loopback reverse-proxy/inspector shared by rehearsal & live modes.

    Swaps ONLY the terminal upstream URL & credential injection.
    Never follows redirects, never auto-downgrades, and never double-settles the meter.
    """

    def __init__(
        self,
        *,
        target_base_url: str,
        batch_id: str,
        meter: CrossProcessMeterServer,
        api_key: str = "sk-rehearsal-synthetic",
        allowed_paths: tuple[str, ...] = ("/v1/chat/completions", "/v1/responses", "/v1/models"),
    ):
        self.target_base_url = target_base_url.rstrip("/")
        self.batch_id = batch_id
        self.meter = meter
        self._api_key = api_key
        self.allowed_paths = allowed_paths
        self.port = synth.free_port()
        self.url = f"http://{synth.HOST}:{self.port}"
        self.lock = threading.Lock()
        self.records: list[dict] = []
        self.cancelled = False
        self._httpd: _ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    def reset_records(self) -> None:
        with self.lock:
            self.records.clear()

    def snapshot_records(self) -> list[dict]:
        with self.lock:
            return list(self.records)

    def cancel(self) -> None:
        with self.lock:
            self.cancelled = True

    def start(self) -> "PilotUpstreamGateway":
        gw = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def _send_json_err(self, code: int, reason: str):
                raw = json.dumps({"error": {"message": reason, "type": "w9_gateway_blocked"}}, ensure_ascii=False).encode("utf-8")
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):
                self._forward("GET")

            def do_POST(self):
                self._forward("POST")

            def _forward(self, method: str):
                path = self.path.split("?", 1)[0]
                if path not in gw.allowed_paths:
                    self._send_json_err(403, f"disallowed_path:{path}")
                    return
                with gw.lock:
                    if gw.cancelled:
                        self._send_json_err(499, "gateway_cancelled")
                        return
                active, reason = gw.meter.is_batch_active(gw.batch_id)
                if not active:
                    self._send_json_err(403, f"meter_inactive:{reason}")
                    return

                length = int(self.headers.get("Content-Length", "0") or "0")
                raw_req = self.rfile.read(length) if length > 0 else b""
                try:
                    req_json = json.loads(raw_req.decode("utf-8")) if raw_req else {}
                except Exception:
                    req_json = {}

                target = urllib.parse.urlparse(gw.target_base_url)
                if target.scheme not in ("http", "https") or not target.hostname:
                    self._send_json_err(400, "invalid_target_url")
                    return

                conn_cls = http.client.HTTPSConnection if target.scheme == "https" else http.client.HTTPConnection
                port = target.port or (443 if target.scheme == "https" else 80)
                base_path = target.path.rstrip("/")
                forward_path = path
                if base_path.endswith("/v1") and path.startswith("/v1"):
                    forward_path = base_path[:-3] + path
                else:
                    forward_path = base_path + path

                fwd_headers = {
                    "Content-Type": self.headers.get("Content-Type", "application/json"),
                    "Authorization": f"Bearer {gw._api_key}",
                    "Accept": self.headers.get("Accept", "*/*"),
                }

                t0 = time.monotonic()
                ttft_ms: float | None = None
                resp_chunks: list[bytes] = []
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
                        self._send_json_err(502, err_reason)
                        return

                    self.send_response(status)
                    ct = up_resp.getheader("Content-Type", "application/octet-stream")
                    self.send_header("Content-Type", ct)
                    self.send_header("Connection", "close")
                    self.end_headers()
                    while True:
                        chunk = up_resp.read(4096)
                        if not chunk:
                            break
                        if ttft_ms is None:
                            ttft_ms = round((time.monotonic() - t0) * 1000.0, 2)
                        resp_chunks.append(chunk)
                        self.wfile.write(chunk)
                        self.wfile.flush()
                except Exception as exc:
                    err_reason = f"upstream_error:{type(exc).__name__}"
                    if not resp_chunks:
                        try:
                            self._send_json_err(502, err_reason)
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
                            "raw_req_bytes": len(raw_req),
                            "request_body": req_json,
                            "raw_resp_text": raw_resp.decode("utf-8", errors="replace"),
                            "ttft_ms": ttft_ms,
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
