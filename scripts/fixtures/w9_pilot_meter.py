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


def allowed_paths_for_protocol(protocol: str) -> tuple[str, ...]:
    if protocol == "openai-completions":
        return ("/v1/chat/completions",)
    if protocol == "openai-responses":
        return ("/v1/responses",)
    raise ValueError(f"unsupported frozen protocol: {protocol!r}")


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
                    try:
                        allowed = allowed_paths_for_protocol(want_proto)
                    except ValueError:
                        allowed = ()
                    if path not in allowed:
                        b["denied_count"] += 1
                        return False, f"disallowed_protocol_path:{path}", None
                    want_model = str(frozen_plan.get("model_version") or "")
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


def _extract_sse_text_delta(line: str) -> str:
    """Return non-empty assistant text delta from a single SSE data line, or empty string."""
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
    if obj.get("type") == "response.output_text.delta":
        delta = obj.get("delta")
        if isinstance(delta, str) and delta:
            return delta
        return ""
    for ch in obj.get("choices") or []:
        if not isinstance(ch, dict):
            continue
        delta = ch.get("delta")
        if isinstance(delta, dict):
            content = delta.get("content")
            if isinstance(content, str) and content:
                return content
    return ""


def _extract_request_output_limit(path: str, req_json: dict) -> int | None:
    if not isinstance(req_json, dict):
        return None
    if path == "/v1/responses":
        v = req_json.get("max_output_tokens")
        return v if isinstance(v, int) and not isinstance(v, bool) else None
    for k in ("max_tokens", "max_completion_tokens"):
        v = req_json.get(k)
        if isinstance(v, int) and not isinstance(v, bool):
            return v
    return None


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
                path = self.path.split("?", 1)[0]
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
                req_model = str(req_json.get("model") or "") if isinstance(req_json, dict) else ""
                req_max_out = _extract_request_output_limit(path, req_json)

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
                if base_path.endswith("/v1") and path.startswith("/v1"):
                    forward_path = base_path[:-3] + path
                else:
                    forward_path = base_path + path

                # Never forward internal X-Pi-Tavern-W9-* headers to terminal upstream.
                fwd_headers = {
                    "Content-Type": self.headers.get("Content-Type", "application/json"),
                    "Authorization": f"Bearer {gw._api_key}",
                    "Accept": self.headers.get("Accept", "*/*"),
                }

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
                                if _extract_sse_text_delta(line):
                                    first_text_delta_ms = now_ms
                                    break
                    if first_text_delta_ms is None:
                        tail = sse_line_buf + utf8_dec.decode(b"", final=True)
                        for line in tail.splitlines():
                            if _extract_sse_text_delta(line):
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
