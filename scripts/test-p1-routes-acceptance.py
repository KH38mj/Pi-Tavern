#!/usr/bin/env python3
"""Formal HTTP end-to-end acceptance harness for P1 (Provider Config & Credentials).

Runs a freshly built `pi-tavern` binary against isolated temporary data dirs,
synthetic legacy SQLite copies, fake credentials, and two strictly local
loopback upstream receivers (127.0.0.1). External model requests = 0, cost = $0.

Covers all 4 acceptance groups in docs/LOOP_TASKS.md:
  Group 1: Same-model A/B (different endpoints & same-endpoint dual accounts),
           recall_history + tool continuation, mid-turn revocation/rotation
           between tool return and continuation, delete+recreate isolation.
  Group 2: Stored vs draft probe isolation, legacy POST /api/settings &
           /api/settings/models isolation, unauthorized / Origin: null iframe /
           cross-origin rejections.
  Group 3: Empty DB, legacy direct loopback auth_mode='none' (and no anonymous
           downgrade on missing/revoked), legacy managed org/model with
           modelsSource="" vs "upstream", manual Pi models.json preservation,
           unresolved summary isolation across main model switch & auto-archive.
  Group 4: Double upgrade idempotency, BP-2/BP-3/BP-5 crash recovery &
           pre-recovery Fail-Closed gate, downgrade + re-upgrade without
           leaking new account keys, concurrent stale-version writes (409).

Usage:
  CGO_ENABLED=0 go build -trimpath -o /tmp/pi-tavern-p1-verify ./cmd/pi-tavern
  python3 scripts/test-p1-routes-acceptance.py --binary /tmp/pi-tavern-p1-verify
"""
from __future__ import annotations

import argparse
import concurrent.futures
import ctypes
import hashlib
import http.client
import http.server
import json
import os
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable

HOST = "127.0.0.1"
RECALL_MARKER = "P1-SYNTH-RECALL-MARKER-7749"


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind((HOST, 0))
        return int(s.getsockname()[1])


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


@dataclass
class RecordedPacket:
    method: str
    path: str
    auth_header: str
    goog_key_header: str
    model: str
    has_tool_result: bool
    body_has_marker: bool


class LoopbackUpstream:
    """Thread-safe local HTTP upstream receiver supporting /v1/models and /v1/chat/completions."""

    def __init__(self, name: str) -> None:
        self.name = name
        self.port = pick_free_port()
        self.base_url = f"http://{HOST}:{self.port}/v1"
        self.lock = threading.Lock()
        self.packets: list[RecordedPacket] = []
        self.mode: str = "simple"  # "simple" | "recall_then_reply"
        self.expected_auth: str | None = None
        self.before_tool_done_hook: Callable[[], None] | None = None
        self.models_to_list: list[str] = ["shared-model-x", "model-2"]
        self._server: http.server.ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    def start(self) -> None:
        upstream = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt: str, *args: Any) -> None:
                pass

            def do_GET(self) -> None:
                auth = self.headers.get("Authorization", "")
                goog = self.headers.get("x-goog-api-key", "")
                rec = RecordedPacket(
                    method="GET",
                    path=self.path,
                    auth_header=auth,
                    goog_key_header=goog,
                    model="",
                    has_tool_result=False,
                    body_has_marker=False,
                )
                with upstream.lock:
                    upstream.packets.append(rec)
                    models = list(upstream.models_to_list)
                payload = json.dumps(
                    {"object": "list", "data": [{"id": m, "object": "model"} for m in models]}
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw = self.rfile.read(length) if length > 0 else b""
                auth = self.headers.get("Authorization", "")
                goog = self.headers.get("x-goog-api-key", "")
                try:
                    body = json.loads(raw.decode("utf-8")) if raw else {}
                except Exception:
                    body = {}
                model = str(body.get("model", ""))
                messages = body.get("messages") or []
                has_tool = any(
                    isinstance(m, dict) and m.get("role") == "tool" for m in messages
                )
                body_has_marker = RECALL_MARKER in raw.decode("utf-8", errors="ignore")
                rec = RecordedPacket(
                    method="POST",
                    path=self.path,
                    auth_header=auth,
                    goog_key_header=goog,
                    model=model,
                    has_tool_result=has_tool,
                    body_has_marker=body_has_marker,
                )
                with upstream.lock:
                    upstream.packets.append(rec)
                    mode = upstream.mode
                    hook = upstream.before_tool_done_hook

                if mode == "recall_then_reply" and not has_tool:
                    if hook is not None:
                        # Execute mid-turn mutation (e.g. revoke/rotate) BEFORE releasing
                        # the tool_calls turn so it is guaranteed to commit before the
                        # continuation packet is prepared.
                        hook()
                    chunks = [
                        'data: {"id":"cmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_p1_recall","type":"function","function":{"name":"recall_history","arguments":"{\\"query\\":\\"P1-SYNTH-RECALL-MARKER-7749\\"}"}}]},"finish_reason":null}]}\n\n',
                        'data: {"id":"cmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}\n\n',
                        "data: [DONE]\n\n",
                    ]
                else:
                    reply_text = f"[{upstream.name}:{model}] confirmed"
                    if has_tool and body_has_marker:
                        reply_text = f"[{upstream.name}:{model}] recalled {RECALL_MARKER}"
                    chunks = [
                        f'data: {json.dumps({"id":"cmpl-2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":reply_text},"finish_reason":None}]})}\n\n',
                        'data: {"id":"cmpl-2","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n',
                        "data: [DONE]\n\n",
                    ]
                out = "".join(chunks).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

        self._server = http.server.ThreadingHTTPServer((HOST, self.port), Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()

    def reset(self, mode: str = "simple", hook: Callable[[], None] | None = None) -> None:
        with self.lock:
            self.packets.clear()
            self.mode = mode
            self.before_tool_done_hook = hook

    def snapshot(self) -> list[RecordedPacket]:
        with self.lock:
            return list(self.packets)

    def close(self) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
            self._server = None


def _create_win_job_object():
    """Create a per-process Windows Job Object with KILL_ON_JOB_CLOSE (scoped to this process tree)."""
    if os.name != "nt":
        return None
    from ctypes import wintypes as w

    if ctypes.sizeof(w.HANDLE) != 8:
        return None
    dll = ctypes.WinDLL("kernel32", use_last_error=True)
    dll.CreateJobObjectW.restype = w.HANDLE
    job = w.HANDLE(dll.CreateJobObjectW(None, None))
    if not job:
        return None
    limits = (w.DWORD * 36)()
    limits[4] = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
    if not dll.SetInformationJobObject(job, 9, ctypes.byref(limits), ctypes.sizeof(limits)):
        dll.CloseHandle(job)
        return None
    return job


def _assign_win_job(job, proc: subprocess.Popen[bytes]) -> bool:
    if os.name != "nt" or not job:
        return False
    from ctypes import wintypes as w

    dll = ctypes.WinDLL("kernel32", use_last_error=True)
    proc_handle = w.HANDLE(int(proc._handle))
    return bool(dll.AssignProcessToJobObject(job, proc_handle))


def _close_win_job(job, *, terminate: bool = True) -> None:
    if os.name != "nt" or not job:
        return
    dll = ctypes.WinDLL("kernel32", use_last_error=True)
    if terminate:
        try:
            dll.TerminateJobObject(job, 1)
        except Exception:
            pass
    try:
        dll.CloseHandle(job)
    except Exception:
        pass


def _reap_process_tree(proc: subprocess.Popen[bytes], job: Any = None, data_dir: Path | None = None) -> None:
    """Terminate ONLY this spawned process tree and wait for descendant handles (e.g. pi-rpc-cwd) to release."""
    if os.name == "nt":
        if proc.poll() is None:
            try:
                proc.terminate()
            except Exception:
                pass
            try:
                proc.wait(timeout=5)
            except Exception:
                try:
                    proc.kill()
                except Exception:
                    pass
        if job is not None:
            _close_win_job(job, terminate=True)
        try:
            subprocess.run(
                ["taskkill", "/F", "/T", "/PID", str(proc.pid)],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=10,
                check=False,
            )
        except Exception:
            pass
        try:
            proc.wait(timeout=5)
        except Exception:
            pass
        # Wait briefly for Windows directory handles on pi-rpc-cwd to release before temp dir cleanup.
        if data_dir is not None:
            cwd_dir = data_dir / "pi-rpc-cwd"
            deadline = time.time() + 5.0
            while cwd_dir.exists() and time.time() < deadline:
                probe = cwd_dir.parent / f".pi-rpc-cwd-probe-{os.getpid()}"
                try:
                    os.rename(cwd_dir, probe)
                    os.rename(probe, cwd_dir)
                    break
                except OSError:
                    time.sleep(0.1)
    else:
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            except Exception:
                try:
                    proc.terminate()
                except Exception:
                    pass
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                except Exception:
                    try:
                        proc.kill()
                    except Exception:
                        pass
                try:
                    proc.wait(timeout=5)
                except Exception:
                    pass


class TavernInstance:
    """Manages a single isolated pi-tavern server process."""

    def __init__(
        self,
        binary: str,
        data_dir: Path,
        web_token_file: Path | None = None,
        runtime_dir: str = "",
    ) -> None:
        self.binary = binary
        self.data_dir = data_dir
        self.port = pick_free_port()
        self.base_url = f"http://{HOST}:{self.port}"
        self.web_token_file = web_token_file
        self.runtime_dir = runtime_dir
        self.proc: subprocess.Popen[bytes] | None = None
        self._win_job: Any = None

    def start(self) -> None:
        cmd = [
            self.binary,
            "-web",
            f"{HOST}:{self.port}",
            "-data-dir",
            str(self.data_dir),
            "-allow-loopback-upstream",
        ]
        if self.web_token_file is not None:
            cmd.extend(["-web-token-file", str(self.web_token_file)])
        env = os.environ.copy()
        env["NO_PROXY"] = HOST
        env["no_proxy"] = HOST
        env["PI_OFFLINE"] = "1"
        if self.runtime_dir:
            env["PI_TAVERN_PI_RUNTIME"] = self.runtime_dir
        else:
            env.pop("PI_TAVERN_PI_RUNTIME", None)
        popen_kwargs: dict[str, Any] = {
            "stdout": subprocess.DEVNULL,
            "stderr": subprocess.PIPE,
            "env": env,
        }
        if os.name == "nt":
            popen_kwargs["creationflags"] = subprocess.CREATE_NEW_PROCESS_GROUP
            self._win_job = _create_win_job_object()
        else:
            popen_kwargs["start_new_session"] = True
        self.proc = subprocess.Popen(cmd, **popen_kwargs)
        if os.name == "nt" and self._win_job is not None:
            _assign_win_job(self._win_job, self.proc)
        deadline = time.time() + 15.0
        while time.time() < deadline:
            if self.proc.poll() is not None:
                err = self.proc.stderr.read().decode("utf-8", errors="ignore") if self.proc.stderr else ""
                raise RuntimeError(f"pi-tavern exited early ({self.proc.returncode}): {err}")
            try:
                status, _ = self.request("GET", "/api/routes")
                if status in (200, 401):
                    return
            except Exception:
                time.sleep(0.1)
        raise RuntimeError("timed out waiting for pi-tavern server")

    def stop(self) -> None:
        if self.proc is not None:
            _reap_process_tree(self.proc, self._win_job, self.data_dir)
            self._win_job = None
            if self.proc.stderr is not None:
                self.proc.stderr.close()
            self.proc = None

    def request(
        self,
        method: str,
        path: str,
        body: Any = None,
        headers: dict[str, str] | None = None,
        timeout: float = 20.0,
    ) -> tuple[int, Any]:
        url = self.base_url + path
        data = None
        hdrs = {"Accept": "application/json"}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            hdrs["Content-Type"] = "application/json"
        if headers:
            hdrs.update(headers)
        req = urllib.request.Request(url, data=data, headers=hdrs, method=method)
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = resp.read().decode("utf-8", errors="replace")
                try:
                    return resp.status, json.loads(raw) if raw else {}
                except Exception:
                    return resp.status, raw
        except urllib.error.HTTPError as e:
            raw = e.read().decode("utf-8", errors="replace")
            try:
                return e.code, json.loads(raw) if raw else {}
            except Exception:
                return e.code, raw

    def cross_origin_post(self, path: str, body: dict[str, Any], headers: dict[str, str]) -> tuple[int, Any]:
        # The origin guard can reject on headers alone. A separate body write
        # can race the early close on Windows, losing the 403 before we read it.
        # Send these small loopback fixtures together. Never retry a POST or
        # treat a connection reset as a successful rejection.
        payload = json.dumps(body).encode("utf-8")
        lines = [
            f"POST {path} HTTP/1.1",
            f"Host: {HOST}:{self.port}",
            "Accept: application/json",
            "Content-Type: application/json",
            f"Content-Length: {len(payload)}",
            "Connection: close",
            *(f"{key}: {value}" for key, value in headers.items()),
        ]
        head = ("\r\n".join(lines) + "\r\n\r\n").encode("ascii")
        with socket.create_connection((HOST, self.port), timeout=20.0) as sock:
            sock.sendall(head + payload)
            with http.client.HTTPResponse(sock, method="POST") as resp:
                resp.begin()
                return resp.status, json.loads(resp.read())

    def upload_preset(self, filename: str, preset_obj: dict[str, Any], timeout: float = 20.0) -> tuple[int, Any]:
        boundary = "----PiTavernAcceptanceBoundary7MA4YWxkTrZu0gW"
        payload_bytes = json.dumps(preset_obj).encode("utf-8")
        body = (
            f"--{boundary}\r\n"
            f'Content-Disposition: form-data; name="files"; filename="{filename}"\r\n'
            f"Content-Type: application/json\r\n\r\n"
        ).encode("utf-8") + payload_bytes + f"\r\n--{boundary}--\r\n".encode("utf-8")
        req = urllib.request.Request(
            self.base_url + "/api/presets/upload",
            data=body,
            headers={
                "Content-Type": f"multipart/form-data; boundary={boundary}",
                "Accept": "application/json",
            },
            method="POST",
        )
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = resp.read().decode("utf-8", errors="replace")
                return resp.status, json.loads(raw) if raw else {}
        except urllib.error.HTTPError as e:
            raw = e.read().decode("utf-8", errors="replace")
            try:
                return e.code, json.loads(raw) if raw else {}
            except Exception:
                return e.code, raw

    def chat_stream(
        self,
        session_id: str,
        content: str,
        headers: dict[str, str] | None = None,
        timeout: float = 30.0,
        model: str = "",
    ) -> tuple[int, list[dict[str, Any]], str]:
        url = self.base_url + "/api/chat/stream"
        payload: dict[str, Any] = {"sessionId": session_id, "content": content}
        if model:
            payload["model"] = model
        data = json.dumps(payload).encode("utf-8")
        hdrs = {"Content-Type": "application/json", "Accept": "text/event-stream"}
        if headers:
            hdrs.update(headers)
        req = urllib.request.Request(url, data=data, headers=hdrs, method="POST")
        events: list[dict[str, Any]] = []
        raw_text = ""
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw_text = resp.read().decode("utf-8", errors="replace")
                status = resp.status
        except urllib.error.HTTPError as e:
            raw_text = e.read().decode("utf-8", errors="replace")
            status = e.code
        for line in raw_text.splitlines():
            if line.startswith("data: "):
                payload = line[6:].strip()
                if payload and payload != "[DONE]":
                    try:
                        events.append(json.loads(payload))
                    except Exception:
                        pass
        return status, events, raw_text


def seed_card_and_session(
    data_dir: Path,
    session_id: str = "sess-p1-accept",
    extra_turns: int = 0,
    old_assistant_ms: int | None = None,
) -> str:
    """Seed a synthetic V2 card and session with a recallable history marker."""
    db_path = data_dir / "pi-tavern.db"
    card_path = data_dir / "p1_synth_card.json"
    card_obj = {
        "spec": "chara_card_v2",
        "spec_version": "2.0",
        "data": {
            "name": "P1 Synth Host",
            "description": "Isolated synthetic card for P1 acceptance.",
            "first_mes": f"Welcome. Archive note: {RECALL_MARKER}.",
        },
    }
    card_bytes = json.dumps(card_obj).encode("utf-8")
    card_path.write_bytes(card_bytes)
    st_stat = card_path.stat()
    summary_json = json.dumps({
        "id": "p1-synth-card",
        "filePath": str(card_path),
        "fileSize": st_stat.st_size,
        "mtimeNs": st_stat.st_mtime_ns,
        "name": "P1 Synth Host",
        "spec": "chara_card_v2",
    })
    conn = sqlite3.connect(str(db_path))
    try:
        now = int(time.time() * 1000)
        conn.execute(
            """
            INSERT OR REPLACE INTO card_index (id, file_path, file_size, mtime_ns, name, spec, summary_json, indexed_at)
            VALUES ('p1-synth-card', ?, ?, ?, 'P1 Synth Host', 'chara_card_v2', ?, ?)
            """,
            (str(card_path), st_stat.st_size, st_stat.st_mtime_ns, summary_json, now),
        )
        conn.execute(
            """
            INSERT OR REPLACE INTO sessions (id, card_id, title, vars_json, state_revision, created_at, updated_at)
            VALUES (?, 'p1-synth-card', 'P1 Acceptance Session', '{"hp":10}', 0, ?, ?)
            """,
            (session_id, now, now),
        )
        base_ts = old_assistant_ms if old_assistant_ms is not None else now - 60_000
        conn.execute(
            """
            INSERT INTO turns (session_id, role, content, created_at)
            VALUES (?, 'assistant', ?, ?)
            """,
            (session_id, f"Opening floor containing secret marker {RECALL_MARKER}.", base_ts),
        )
        for i in range(extra_turns):
            role = "user" if i % 2 == 0 else "assistant"
            ts = (base_ts + (i + 1) * 1000)
            conn.execute(
                """
                INSERT INTO turns (session_id, role, content, created_at)
                VALUES (?, ?, ?, ?)
                """,
                (session_id, role, f"Synthetic history floor #{i+1} for archive test.", ts),
            )
        conn.commit()
    finally:
        conn.close()
    return session_id


def count_assistant_turns(data_dir: Path, session_id: str) -> int:
    conn = sqlite3.connect(str(data_dir / "pi-tavern.db"))
    try:
        row = conn.execute(
            "SELECT COUNT(*) FROM turns WHERE session_id = ? AND role = 'assistant'",
            (session_id,),
        ).fetchone()
        return int(row[0]) if row else 0
    finally:
        conn.close()


def count_chapters(data_dir: Path, session_id: str) -> int:
    conn = sqlite3.connect(str(data_dir / "pi-tavern.db"))
    try:
        row = conn.execute(
            "SELECT COUNT(*) FROM session_chapters WHERE session_id = ?",
            (session_id,),
        ).fetchone()
        return int(row[0]) if row else 0
    finally:
        conn.close()


def read_app_settings_raw(data_dir: Path) -> str:
    conn = sqlite3.connect(str(data_dir / "pi-tavern.db"))
    try:
        row = conn.execute("SELECT value FROM app_settings WHERE key = 'main'").fetchone()
        return str(row[0]) if row else ""
    finally:
        conn.close()


def validate_dual_pi_models_response(
    body: Any,
    route_a_id: str,
    route_b_id: str,
    raw_model_id: str,
) -> tuple[bool, str]:
    """Strictly verify GET /api/pi/models binds both same-model routes without cross-binding.

    Checks:
      1. piModels contains distinct objects for route_a_id and route_b_id with exact
         (routeId, provider="pt-rt-<routeId>", modelId=raw_model_id, id="pt-rt-<routeId>/<raw_model_id>").
      2. Flat models string list contains BOTH composite IDs.
      3. No piModels entry for either route or provider has mismatched/cross-bound fields.
    """
    if not isinstance(body, dict):
        return False, "response_not_object"
    if not route_a_id or not route_b_id or route_a_id == route_b_id or not raw_model_id:
        return False, "invalid_expected_ids"
    pi_models = body.get("piModels")
    flat_models = body.get("models")
    if not isinstance(pi_models, list) or not isinstance(flat_models, list):
        return False, "missing_piModels_or_models_list"
    if not all(isinstance(x, str) for x in flat_models):
        return False, "models_not_string_list"

    expected = {
        route_a_id: (f"pt-rt-{route_a_id}", raw_model_id, f"pt-rt-{route_a_id}/{raw_model_id}"),
        route_b_id: (f"pt-rt-{route_b_id}", raw_model_id, f"pt-rt-{route_b_id}/{raw_model_id}"),
    }
    expected_providers = {v[0]: k for k, v in expected.items()}
    matched_routes: set[str] = set()

    for m in pi_models:
        if not isinstance(m, dict):
            return False, "piModels_entry_not_object"
        rid = str(m.get("routeId", ""))
        prov = str(m.get("provider", ""))
        mid = str(m.get("modelId", ""))
        comp_id = str(m.get("id", ""))
        # Reject any cross-binding where routeId or provider belongs to one of our two routes
        # but the tuple (routeId, provider, modelId, id) is inconsistent.
        if rid in expected or prov in expected_providers:
            target_rid = rid if rid in expected else expected_providers[prov]
            exp_prov, exp_mid, exp_comp = expected[target_rid]
            if rid != target_rid or prov != exp_prov or mid != exp_mid or comp_id != exp_comp:
                return False, f"binding_mismatch:rid={rid},prov={prov},modelId={mid},id={comp_id}"
            matched_routes.add(target_rid)

    if matched_routes != {route_a_id, route_b_id}:
        return False, f"missing_routes:matched={sorted(matched_routes)}"
    for rid, (_, _, exp_comp) in expected.items():
        if exp_comp not in flat_models:
            return False, f"missing_flat_id:{exp_comp}"
    return True, "ok"


def create_legacy_db(data_dir: Path, settings_obj: dict[str, Any]) -> None:
    """Create a synthetic pre-P1 legacy SQLite DB containing ONLY app_settings['main']."""
    data_dir.mkdir(parents=True, exist_ok=True)
    db_path = data_dir / "pi-tavern.db"
    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute(
            """
            CREATE TABLE IF NOT EXISTS app_settings (
                key TEXT PRIMARY KEY,
                value TEXT NOT NULL
            )
            """
        )
        conn.execute(
            "INSERT OR REPLACE INTO app_settings (key, value) VALUES ('main', ?)",
            (json.dumps(settings_obj),),
        )
        conn.commit()
    finally:
        conn.close()


def extract_sse_error(events: list[dict[str, Any]], raw: str) -> str:
    for ev in events:
        if ev.get("type") == "error":
            return str(ev.get("error") or ev.get("message") or ev)
    if "error" in raw.lower():
        return raw[:200]
    return ""


@dataclass
class CaseReport:
    case_id: str
    group: str
    run_path: str
    expected_a: int
    actual_a: int
    expected_b: int
    actual_b: int
    auth_matched: bool
    target_error: str
    assistant_commit_delta: int
    passed: bool
    detail: str = ""


def switch_to_direct_preserving_routes(srv: TavernInstance, aux_url: str) -> None:
    """When bundled Pi is absent (Linux), ensure multi-route isolation then set runtimeMode='direct'
    so POST /api/chat/stream verifies live outbound packets without altering migrated routes/summary."""
    _, rstate = srv.request("GET", "/api/routes")
    routes = rstate.get("routes", [])
    has_non_legacy = any(r.get("routeId") != "rt_legacy_v1" for r in routes)
    if len(routes) <= 1 and not has_non_legacy:
        c, _ = srv.request("POST", "/api/routes", {
            "configVersion": rstate["configVersion"],
            "displayName": "Aux Isolation Route",
            "kind": "custom",
            "api": "openai-completions",
            "baseUrl": aux_url,
            "authMode": "required",
            "defaultModel": "aux-unused",
        })
        assert c == 200
    _, st_body = srv.request("GET", "/api/settings")
    cfg = st_body["settings"]
    cfg["runtimeMode"] = "direct"
    c, _ = srv.request("POST", "/api/settings", cfg)
    assert c == 200


def run_all(binary: str, runtime_dir: str = "") -> list[CaseReport]:
    reports: list[CaseReport] = []
    up_a = LoopbackUpstream("A")
    up_b = LoopbackUpstream("B")
    up_a.start()
    up_b.start()

    try:
        # =====================================================================
        # GROUP 1: Same-model A/B (diff endpoints & same-endpoint dual accounts),
        #          recall_history + continuation, mid-turn revoke/rotate, delete+recreate
        # =====================================================================
        with tempfile.TemporaryDirectory(prefix="p1-g1-") as tmp:
            d1 = Path(tmp)
            srv = TavernInstance(binary, d1)
            srv.start()
            try:
                # Set direct mode via POST /api/settings (since bundled Pi is absent on Linux)
                st_code, st_body = srv.request("GET", "/api/settings")
                assert st_code == 200
                cfg = st_body["settings"]
                cfg["runtimeMode"] = "direct"
                st_code, _ = srv.request("POST", "/api/settings", cfg)
                assert st_code == 200

                sess_id = seed_card_and_session(d1)

                # Create Route A (endpoint A) and Route B (endpoint B) with SAME model name
                _, rstate = srv.request("GET", "/api/routes")
                cv = rstate["configVersion"]
                code, res_a = srv.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "Route A",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "shared-model-x",
                    "apiKey": "sk-p1-fake-route-a",
                })
                assert code == 200, f"create A failed: {code} {res_a}"
                route_a = res_a["route"]["routeId"]
                ver_a = res_a["route"]["version"]
                cv = res_a["configVersion"]

                code, res_b = srv.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "Route B",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_b.base_url,
                    "authMode": "required",
                    "defaultModel": "shared-model-x",
                    "apiKey": "sk-p1-fake-route-b",
                })
                assert code == 200, f"create B failed: {code} {res_b}"
                route_b = res_b["route"]["routeId"]
                ver_b = res_b["route"]["version"]
                cv = res_b["configVersion"]

                # --- Case 1a-A: Select Route A, recall_history + continuation ---
                code, sel_a = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": route_a,
                    "modelId": "shared-model-x",
                })
                assert code == 200, f"select A failed: {code} {sel_a}"
                cv = sel_a["configVersion"]

                up_a.reset("recall_then_reply")
                up_b.reset("recall_then_reply")
                before = count_assistant_turns(d1, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "Check archive on Route A")
                after = count_assistant_turns(d1, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                auth_ok = (
                    len(pa) == 2
                    and all(p.auth_header == "Bearer sk-p1-fake-route-a" for p in pa)
                    and all(p.model == "shared-model-x" for p in pa)
                    and all(p.path == "/v1/chat/completions" for p in pa)
                    and pa[1].has_tool_result
                    and pa[1].body_has_marker
                )
                ok = sc == 200 and len(pa) == 2 and len(pb) == 0 and auth_ok and (after - before) == 1
                reports.append(CaseReport(
                    case_id="G1-1a-RouteA-DiffEndpoint",
                    group="G1",
                    run_path="direct/http POST /api/chat/stream",
                    expected_a=2, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=extract_sse_error(evs, raw),
                    assistant_commit_delta=after - before,
                    passed=ok,
                    detail="Route A recall_history + continuation",
                ))

                # --- Case 1a-B: Switch to Route B (same model, diff endpoint) ---
                code, sel_b = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": route_b,
                    "modelId": "shared-model-x",
                })
                assert code == 200, f"select B failed: {code} {sel_b}"
                cv = sel_b["configVersion"]

                up_a.reset("recall_then_reply")
                up_b.reset("recall_then_reply")
                before = count_assistant_turns(d1, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "Check archive on Route B")
                after = count_assistant_turns(d1, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                auth_ok = (
                    len(pb) == 2
                    and all(p.auth_header == "Bearer sk-p1-fake-route-b" for p in pb)
                    and all(p.model == "shared-model-x" for p in pb)
                    and pb[1].has_tool_result
                    and pb[1].body_has_marker
                )
                ok = sc == 200 and len(pa) == 0 and len(pb) == 2 and auth_ok and (after - before) == 1
                reports.append(CaseReport(
                    case_id="G1-1a-RouteB-DiffEndpoint",
                    group="G1",
                    run_path="direct/http POST /api/chat/stream",
                    expected_a=0, actual_a=len(pa),
                    expected_b=2, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=extract_sse_error(evs, raw),
                    assistant_commit_delta=after - before,
                    passed=ok,
                    detail="Route B recall_history + continuation",
                ))

                # --- Case 1b: Same-endpoint dual accounts (A2 & B2 both on up_a.base_url) ---
                code, res_a2 = srv.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "SameEP Account A2",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "shared-model-x",
                    "apiKey": "sk-p1-fake-sameep-a2",
                })
                assert code == 200
                route_a2 = res_a2["route"]["routeId"]
                cv = res_a2["configVersion"]

                code, res_b2 = srv.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "SameEP Account B2",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "shared-model-x",
                    "apiKey": "sk-p1-fake-sameep-b2",
                })
                assert code == 200
                route_b2 = res_b2["route"]["routeId"]
                cv = res_b2["configVersion"]

                code, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv, "routeId": route_a2, "modelId": "shared-model-x",
                })
                assert code == 200
                cv = sel["configVersion"]
                up_a.reset("recall_then_reply")
                up_b.reset("recall_then_reply")
                before = count_assistant_turns(d1, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "SameEP A2 turn")
                after_a2 = count_assistant_turns(d1, sess_id)
                pa_a2 = up_a.snapshot()
                auth_a2 = len(pa_a2) == 2 and all(p.auth_header == "Bearer sk-p1-fake-sameep-a2" for p in pa_a2)

                code, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv, "routeId": route_b2, "modelId": "shared-model-x",
                })
                assert code == 200
                cv = sel["configVersion"]
                up_a.reset("recall_then_reply")
                sc2, evs2, raw2 = srv.chat_stream(sess_id, "SameEP B2 turn")
                after_b2 = count_assistant_turns(d1, sess_id)
                pa_b2 = up_a.snapshot()
                auth_b2 = len(pa_b2) == 2 and all(p.auth_header == "Bearer sk-p1-fake-sameep-b2" for p in pa_b2)
                ok = (
                    sc == 200 and sc2 == 200
                    and auth_a2 and auth_b2
                    and (after_a2 - before) == 1 and (after_b2 - after_a2) == 1
                )
                reports.append(CaseReport(
                    case_id="G1-1b-SameEndpoint-DualAccounts",
                    group="G1",
                    run_path="direct/http POST /api/chat/stream",
                    expected_a=4, actual_a=len(pa_a2) + len(pa_b2),
                    expected_b=0, actual_b=len(up_b.snapshot()),
                    auth_matched=auth_a2 and auth_b2,
                    target_error="",
                    assistant_commit_delta=(after_b2 - before),
                    passed=ok,
                    detail="Same endpoint A2(2 pkts) + B2(2 pkts) with distinct Bearer keys",
                ))

                # --- Case 1c: Mid-turn revocation between tool return and continuation ---
                code, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv, "routeId": route_a, "modelId": "shared-model-x",
                })
                assert code == 200
                cv = sel["configVersion"]
                revoke_result: dict[str, Any] = {}

                def revoke_hook() -> None:
                    rc, rb = srv.request("POST", "/api/routes/credentials", {
                        "routeId": route_a,
                        "version": ver_a,
                        "action": "revoke",
                    })
                    revoke_result["code"] = rc
                    revoke_result["body"] = rb

                up_a.reset("recall_then_reply", hook=revoke_hook)
                up_b.reset("simple")
                before = count_assistant_turns(d1, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "Mid-turn revoke test")
                after = count_assistant_turns(d1, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                err_msg = extract_sse_error(evs, raw)
                auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-route-a"
                ok = (
                    revoke_result.get("code") == 200
                    and len(pa) == 1
                    and len(pb) == 0
                    and auth_ok
                    and (after - before) == 0
                    and ("revoked" in err_msg.lower() or "撤" in err_msg or err_msg != "")
                )
                reports.append(CaseReport(
                    case_id="G1-1c-MidTurn-Revoke-Before-Continuation",
                    group="G1",
                    run_path="direct/http POST /api/chat/stream + POST /api/routes/credentials(revoke)",
                    expected_a=1, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=err_msg,
                    assistant_commit_delta=after - before,
                    passed=ok,
                    detail="Packet 1 succeeded, revoked before packet 2 -> 0 continuation packets, 0 commit",
                ))
                # Re-authorize Route A and confirm monotonic credentialVersion & no resurrected commit
                _, rstate = srv.request("GET", "/api/routes")
                cv = rstate["configVersion"]
                ra_view = [r for r in rstate["routes"] if r["routeId"] == route_a][0]
                ver_a = ra_view["version"]
                old_cred_ver = ra_view["credentialVersion"]
                old_cred_ref = ra_view["credentialRef"]
                rc, rb = srv.request("POST", "/api/routes/credentials", {
                    "routeId": route_a,
                    "version": ver_a,
                    "action": "set",
                    "apiKey": "sk-p1-fake-route-a-reauth",
                })
                assert rc == 200 and rb["credentialVersion"] == old_cred_ver + 1 and rb["credentialRef"] != old_cred_ref
                cv = rb["configVersion"]
                assert count_assistant_turns(d1, sess_id) == before

                # --- Case 1d: Mid-turn rotation between tool return and continuation ---
                code, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv, "routeId": route_b, "modelId": "shared-model-x",
                })
                assert code == 200
                cv = sel["configVersion"]
                rotate_result: dict[str, Any] = {}

                def rotate_hook() -> None:
                    rc2, rb2 = srv.request("POST", "/api/routes/credentials", {
                        "routeId": route_b,
                        "version": ver_b,
                        "action": "set",
                        "apiKey": "sk-p1-fake-route-b-rotated",
                    })
                    rotate_result["code"] = rc2
                    rotate_result["body"] = rb2

                up_a.reset("simple")
                up_b.reset("recall_then_reply", hook=rotate_hook)
                before = count_assistant_turns(d1, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "Mid-turn rotate test")
                after = count_assistant_turns(d1, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                err_msg = extract_sse_error(evs, raw)
                auth_ok = len(pb) == 1 and pb[0].auth_header == "Bearer sk-p1-fake-route-b"
                ok = (
                    rotate_result.get("code") == 200
                    and len(pa) == 0
                    and len(pb) == 1
                    and auth_ok
                    and (after - before) == 0
                    and err_msg != ""
                )
                reports.append(CaseReport(
                    case_id="G1-1d-MidTurn-Rotate-Before-Continuation",
                    group="G1",
                    run_path="direct/http POST /api/chat/stream + POST /api/routes/credentials(set)",
                    expected_a=0, actual_a=len(pa),
                    expected_b=1, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=err_msg,
                    assistant_commit_delta=after - before,
                    passed=ok,
                    detail="Packet 1 succeeded, rotated before packet 2 -> 0 continuation packets, 0 commit",
                ))

                # --- Case 1e: Delete & recreate same-name/same-URL route ---
                _, rstate = srv.request("GET", "/api/routes")
                cv = rstate["configVersion"]
                ra_view = [r for r in rstate["routes"] if r["routeId"] == route_a][0]
                code, del_res = srv.request("DELETE", f"/api/routes?routeId={route_a}&version={ra_view['version']}")
                assert code == 200, f"delete A failed: {code} {del_res}"
                cv = del_res["configVersion"]

                code, rec_res = srv.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "Route A",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "shared-model-x",
                })
                assert code == 200
                new_route_a = rec_res["route"]["routeId"]
                assert new_route_a != route_a
                assert rec_res["route"]["credentialStatus"] == "missing"
                cv = rec_res["configVersion"]

                code, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv, "routeId": new_route_a, "modelId": "shared-model-x",
                })
                assert code == 200
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(d1, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "Recreated route without key")
                after = count_assistant_turns(d1, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                err_msg = extract_sse_error(evs, raw)
                ok = len(pa) == 0 and len(pb) == 0 and (after - before) == 0 and err_msg != ""
                reports.append(CaseReport(
                    case_id="G1-1e-DeleteRecreate-NoAuthResurrection",
                    group="G1",
                    run_path="direct/http DELETE+POST /api/routes + POST /api/chat/stream",
                    expected_a=0, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=True,
                    target_error=err_msg,
                    assistant_commit_delta=after - before,
                    passed=ok,
                    detail=f"old={route_a} new={new_route_a} status=missing -> 0 packets, 0 commit",
                ))
            finally:
                srv.stop()

        # =====================================================================
        # GROUP 2: Probe isolation (stored vs draft), legacy /api/settings &
        #          /api/settings/models isolation, unauthorized & Origin: null
        # =====================================================================
        with tempfile.TemporaryDirectory(prefix="p1-g2-") as tmp:
            d2 = Path(tmp)
            srv = TavernInstance(binary, d2)
            srv.start()
            try:
                _, st_body = srv.request("GET", "/api/settings")
                cfg = st_body["settings"]
                cfg["runtimeMode"] = "direct"
                srv.request("POST", "/api/settings", cfg)
                sess_id = seed_card_and_session(d2)

                _, rstate = srv.request("GET", "/api/routes")
                cv = rstate["configVersion"]
                _, ra = srv.request("POST", "/api/routes", {
                    "configVersion": cv, "displayName": "Probe A", "kind": "custom",
                    "api": "openai-completions", "baseUrl": up_a.base_url,
                    "authMode": "required", "defaultModel": "shared-model-x",
                    "apiKey": "sk-p1-fake-probe-a",
                })
                route_a = ra["route"]["routeId"]
                cv = ra["configVersion"]
                _, rb = srv.request("POST", "/api/routes", {
                    "configVersion": cv, "displayName": "Probe B", "kind": "custom",
                    "api": "openai-completions", "baseUrl": up_a.base_url,
                    "authMode": "required", "defaultModel": "shared-model-x",
                    "apiKey": "sk-p1-fake-probe-b",
                })
                route_b = rb["route"]["routeId"]
                cv = rb["configVersion"]
                _, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv, "routeId": route_a, "modelId": "shared-model-x",
                })
                cv = sel["configVersion"]

                # --- Case 2a: Stored probes use ONLY specified route's key ---
                up_a.reset("simple")
                up_b.reset("simple")
                c1, b1 = srv.request("POST", "/api/routes/probe", {"mode": "stored", "routeId": route_a})
                c2, b2 = srv.request("POST", "/api/routes/probe", {"mode": "stored", "routeId": route_b})
                pa = up_a.snapshot()
                auth_ok = (
                    len(pa) == 2
                    and pa[0].auth_header == "Bearer sk-p1-fake-probe-a"
                    and pa[1].auth_header == "Bearer sk-p1-fake-probe-b"
                )
                reports.append(CaseReport(
                    case_id="G2-2a-StoredProbe-AccountIsolation",
                    group="G2",
                    run_path="http POST /api/routes/probe(stored)",
                    expected_a=2, actual_a=len(pa),
                    expected_b=0, actual_b=len(up_b.snapshot()),
                    auth_matched=auth_ok,
                    target_error="",
                    assistant_commit_delta=0,
                    passed=(c1 == 200 and c2 == 200 and auth_ok),
                    detail="Stored probe A used key A, stored probe B used key B",
                ))

                # --- Case 2b: Draft probe missing key does NOT borrow stored key ---
                up_a.reset("simple")
                c_draft, b_draft = srv.request("POST", "/api/routes/probe", {
                    "mode": "draft",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "apiKey": "",
                })
                pa = up_a.snapshot()
                err_code = str(b_draft.get("error", "")) if isinstance(b_draft, dict) else str(b_draft)
                ok = c_draft == 400 and err_code == "credential_required" and len(pa) == 0
                reports.append(CaseReport(
                    case_id="G2-2b-DraftProbe-MissingKey-NoBorrow",
                    group="G2",
                    run_path="http POST /api/routes/probe(draft)",
                    expected_a=0, actual_a=len(pa),
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error=f"{c_draft}:{err_code}",
                    assistant_commit_delta=0,
                    passed=ok,
                    detail="Draft probe on same URL with empty key -> 400 credential_required, 0 pkts",
                ))

                # --- Case 2c: Stored probe with overridden baseUrl -> 400 credential_scope_mismatch ---
                up_a.reset("simple")
                up_b.reset("simple")
                c_mix, b_mix = srv.request("POST", "/api/routes/probe", {
                    "mode": "stored",
                    "routeId": route_a,
                    "baseUrl": up_b.base_url,
                })
                err_code = str(b_mix.get("error", "")) if isinstance(b_mix, dict) else str(b_mix)
                ok = c_mix == 400 and err_code == "credential_scope_mismatch" and len(up_a.snapshot()) == 0 and len(up_b.snapshot()) == 0
                reports.append(CaseReport(
                    case_id="G2-2c-StoredProbe-OverrideRejected",
                    group="G2",
                    run_path="http POST /api/routes/probe(stored+baseUrl)",
                    expected_a=0, actual_a=len(up_a.snapshot()),
                    expected_b=0, actual_b=len(up_b.snapshot()),
                    auth_matched=True,
                    target_error=f"{c_mix}:{err_code}",
                    assistant_commit_delta=0,
                    passed=ok,
                    detail="Stored probe mixing baseUrl rejected with 400 credential_scope_mismatch",
                ))

                # --- Case 2d: Legacy POST /api/settings cannot overwrite multi-route config ---
                _, before_routes = srv.request("GET", "/api/routes")
                cfg_hijack = dict(cfg)
                cfg_hijack["baseUrl"] = up_b.base_url
                cfg_hijack["apiKey"] = "sk-legacy-hijack"
                cfg_hijack["defaultModel"] = "hijack-model"
                c_set, _ = srv.request("POST", "/api/settings", cfg_hijack)
                _, after_routes = srv.request("GET", "/api/routes")
                up_a.reset("simple")
                up_b.reset("simple")
                sc, _, _ = srv.chat_stream(sess_id, "Verify route A still active")
                pa, pb = up_a.snapshot(), up_b.snapshot()
                auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-probe-a" and pa[0].model == "shared-model-x"
                unchanged = (
                    before_routes["configVersion"] == after_routes["configVersion"]
                    and before_routes["activeSelection"] == after_routes["activeSelection"]
                )
                ok = c_set == 200 and sc == 200 and unchanged and auth_ok and len(pb) == 0
                reports.append(CaseReport(
                    case_id="G2-2d-LegacySettings-IsolatedFromMultiRoute",
                    group="G2",
                    run_path="http POST /api/settings + POST /api/chat/stream",
                    expected_a=1, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error="",
                    assistant_commit_delta=1,
                    passed=ok,
                    detail="Legacy form did not overwrite Route A/B or credentials",
                ))

                # --- Case 2e: Origin: null (card iframe) & Cross-origin rejected 403, 0 pkts ---
                up_a.reset("simple")
                up_b.reset("simple")
                _, routes_pre = srv.request("GET", "/api/routes")
                bad_headers_list = [
                    {"Origin": "null"},
                    {"Origin": "http://evil.example", "Sec-Fetch-Site": "cross-site"},
                ]
                all_403 = True
                err_codes: list[str] = []
                for bh in bad_headers_list:
                    for path, body in [
                        ("/api/routes", {"configVersion": routes_pre["configVersion"], "displayName": "Evil", "kind": "custom", "api": "openai-completions", "baseUrl": up_a.base_url}),
                        ("/api/routes/credentials", {"routeId": route_a, "version": 1, "action": "revoke"}),
                        ("/api/routes/probe", {"mode": "stored", "routeId": route_a}),
                        ("/api/settings/models", {"baseUrl": up_a.base_url, "providerType": "openai-completions", "apiKey": "sk-evil"}),
                    ]:
                        rc, rb = srv.cross_origin_post(path, body, bh)
                        if rc != 403 or rb.get("error") != "cross-origin browser API access denied":
                            all_403 = False
                        err_codes.append(f"{rc}:{rb.get('error', '') if isinstance(rb, dict) else ''}")
                _, routes_post = srv.request("GET", "/api/routes")
                pa, pb = up_a.snapshot(), up_b.snapshot()
                ok = (
                    all_403 and len(err_codes) == 8 and not pa and not pb
                    and routes_pre["configVersion"] == routes_post["configVersion"]
                    and routes_pre["activeSelection"] == routes_post["activeSelection"]
                )
                reports.append(CaseReport(
                    case_id="G2-2e-CardIframe-CrossOrigin-403",
                    group="G2",
                    run_path="http Origin:null & cross-site -> /api/routes*, /api/settings/models",
                    expected_a=0, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=True,
                    target_error=err_codes[0] if err_codes else "",
                    assistant_commit_delta=0,
                    passed=ok,
                    detail="All 8 untrusted iframe/cross-origin calls returned 403, 0 pkts, config unchanged",
                ))
            finally:
                srv.stop()

        # --- Case 2f: Unauthorized visitor when web-token-file is enabled -> 401, 0 pkts ---
        with tempfile.TemporaryDirectory(prefix="p1-g2-auth-") as tmp:
            d2a = Path(tmp)
            tok_file = d2a / "web.token"
            tok_file.write_text("p1-secret-web-token-1234567890", encoding="utf-8")
            srv = TavernInstance(binary, d2a, web_token_file=tok_file)
            srv.start()
            try:
                up_a.reset("simple")
                c_unauth, b_unauth = srv.request("POST", "/api/routes/probe", {
                    "mode": "draft",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "apiKey": "sk-p1-fake-unauth",
                })
                err_code = str(b_unauth.get("error", "")) if isinstance(b_unauth, dict) else str(b_unauth)
                ok = c_unauth == 401 and len(up_a.snapshot()) == 0
                reports.append(CaseReport(
                    case_id="G2-2f-UnauthVisitor-401",
                    group="G2",
                    run_path="http POST /api/routes/probe (no web token)",
                    expected_a=0, actual_a=len(up_a.snapshot()),
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error=f"{c_unauth}:{err_code}",
                    assistant_commit_delta=0,
                    passed=ok,
                    detail="Unauthorized visitor blocked with 401, 0 outbound packets",
                ))
            finally:
                srv.stop()

        # =====================================================================
        # GROUP 3: Empty DB, legacy direct loopback auth_mode='none',
        #          legacy managed org/model (modelsSource="" vs "upstream"),
        #          manual Pi models.json, unresolved summary + main model switch
        # =====================================================================
        # --- Case 3a: Empty DB ---
        with tempfile.TemporaryDirectory(prefix="p1-g3-empty-") as tmp:
            d3e = Path(tmp)
            srv = TavernInstance(binary, d3e)
            srv.start()
            try:
                up_a.reset("simple")
                c, body = srv.request("GET", "/api/routes")
                ok = (
                    c == 200
                    and len(body.get("routes", [])) == 0
                    and body["activeSelection"]["routeId"] == ""
                    and body["activeSelection"]["summaryStatus"] == "follow_active"
                    and len(up_a.snapshot()) == 0
                )
                reports.append(CaseReport(
                    case_id="G3-3a-EmptyDB-NoFakeRoute",
                    group="G3",
                    run_path="http GET /api/routes (empty data-dir)",
                    expected_a=0, actual_a=len(up_a.snapshot()),
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error="",
                    assistant_commit_delta=0,
                    passed=ok,
                    detail="Empty DB yields 0 routes, follow_active, 0 outbound",
                ))
            finally:
                srv.stop()

        # --- Case 3b: Legacy direct loopback auth_mode='none' + revoke does not downgrade ---
        with tempfile.TemporaryDirectory(prefix="p1-g3-anon-") as tmp:
            d3a = Path(tmp)
            create_legacy_db(d3a, {
                "runtimeMode": "direct",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "",
                "defaultModel": "org/local-model",
                "modelsSource": "",
            })
            srv = TavernInstance(binary, d3a)
            srv.start()
            try:
                sess_id = seed_card_and_session(d3a)
                c, body = srv.request("GET", "/api/routes")
                assert c == 200
                r0 = body["routes"][0]
                migrated_ok = (
                    r0["routeId"] == "rt_legacy_v1"
                    and r0["authMode"] == "none"
                    and r0["credentialStatus"] == "not_required"
                    and r0["defaultModel"] == "org/local-model"
                )
                up_a.reset("recall_then_reply")
                before = count_assistant_turns(d3a, sess_id)
                sc, evs, raw = srv.chat_stream(sess_id, "Anonymous loopback turn")
                after = count_assistant_turns(d3a, sess_id)
                c_pr, _ = srv.request("POST", "/api/routes/probe", {"mode": "stored", "routeId": "rt_legacy_v1"})
                pa = up_a.snapshot()
                no_auth_headers = (
                    len(pa) == 3
                    and all(p.auth_header == "" and p.goog_key_header == "" for p in pa)
                    and pa[0].model == "org/local-model"
                    and pa[1].model == "org/local-model"
                )
                reports.append(CaseReport(
                    case_id="G3-3b-LegacyDirectLoopback-AuthNone",
                    group="G3",
                    run_path="direct/http POST /api/chat/stream + /api/routes/probe",
                    expected_a=3, actual_a=len(pa),
                    expected_b=0, actual_b=0,
                    auth_matched=no_auth_headers,
                    target_error=extract_sse_error(evs, raw),
                    assistant_commit_delta=after - before,
                    passed=(migrated_ok and sc == 200 and c_pr == 200 and no_auth_headers and (after - before) == 1),
                    detail="2 chat pkts + 1 probe pkt with 0 auth headers, model='org/local-model' unsplit",
                ))

                # Set key -> revoke -> must stay auth_mode='required' (no anonymous downgrade)
                rc1, rb1 = srv.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1", "version": r0["version"], "action": "set", "apiKey": "sk-p1-fake-temp",
                })
                assert rc1 == 200 and rb1["authMode"] == "required"
                _, rstate2 = srv.request("GET", "/api/routes")
                ver2 = rstate2["routes"][0]["version"]
                rc2, rb2 = srv.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1", "version": ver2, "action": "revoke",
                })
                assert rc2 == 200 and rb2["authMode"] == "required" and rb2["credentialStatus"] == "revoked"
                up_a.reset("simple")
                before2 = count_assistant_turns(d3a, sess_id)
                sc2, evs2, raw2 = srv.chat_stream(sess_id, "After revoke must fail closed")
                after2 = count_assistant_turns(d3a, sess_id)
                pa2 = up_a.snapshot()
                err2 = extract_sse_error(evs2, raw2)
                reports.append(CaseReport(
                    case_id="G3-3b-Revoked-NoAnonymousDowngrade",
                    group="G3",
                    run_path="direct/http POST /api/chat/stream (after revoke)",
                    expected_a=0, actual_a=len(pa2),
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error=err2,
                    assistant_commit_delta=after2 - before2,
                    passed=(len(pa2) == 0 and (after2 - before2) == 0 and err2 != ""),
                    detail="Revoked route stays auth_mode=required, 0 packets, 0 commit",
                ))

                # Review #1 negative control: saving non-credential preference (cacheTtlSeconds=7200, empty apiKey)
                # must NOT resurrect the revoked legacy key or reset credentialVersion.
                _, st_get = srv.request("GET", "/api/settings")
                pref_cfg = dict(st_get["settings"])
                pref_cfg["cacheTtlSeconds"] = 7200
                pref_cfg["apiKey"] = ""
                c_ps, _ = srv.request("POST", "/api/settings", pref_cfg)
                _, rstate_after_pref = srv.request("GET", "/api/routes")
                up_a.reset("simple")
                before_pref = count_assistant_turns(d3a, sess_id)
                sc_p, evs_p, raw_p = srv.chat_stream(sess_id, "After pref save must remain revoked")
                after_pref = count_assistant_turns(d3a, sess_id)
                pa_pref = up_a.snapshot()
                err_pref = extract_sse_error(evs_p, raw_p)
                r_pref = rstate_after_pref["routes"][0]
                pref_ok = (
                    c_ps == 200
                    and r_pref["credentialStatus"] == "revoked"
                    and r_pref["credentialVersion"] == rb2["credentialVersion"]
                    and len(pa_pref) == 0
                    and (after_pref - before_pref) == 0
                    and "credential_revoked" in err_pref
                )
                reports.append(CaseReport(
                    case_id="G3-3b-Revoked-PrefSave-NoResurrection",
                    group="G3",
                    run_path="direct/http POST /api/settings(cacheTtl=7200) + chat/stream",
                    expected_a=0, actual_a=len(pa_pref),
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error=err_pref,
                    assistant_commit_delta=after_pref - before_pref,
                    passed=pref_ok,
                    detail="Non-credential POST /api/settings kept revoked status & credentialVersion; 0 pkts, 0 commit",
                ))
            finally:
                srv.stop()

            # Review #1 negative control (restart + rotate + pref save + restart):
            # 1) Restart after revoke+pref-save must stay revoked (0 pkts).
            # 2) Explicit re-auth/rotate -> save cacheTtlSeconds=9000 (empty apiKey) -> restart
            #    must keep the rotated key & credentialVersion (never revert to old key).
            srv_re = TavernInstance(binary, d3a)
            srv_re.start()
            try:
                _, rstate_re = srv_re.request("GET", "/api/routes")
                r_re = rstate_re["routes"][0]
                up_a.reset("simple")
                before_re = count_assistant_turns(d3a, sess_id)
                _, evs_re, raw_re = srv_re.chat_stream(sess_id, "After restart still revoked")
                after_re = count_assistant_turns(d3a, sess_id)
                pa_re = up_a.snapshot()
                err_re = extract_sse_error(evs_re, raw_re)
                stayed_revoked_after_restart = (
                    r_re["credentialStatus"] == "revoked"
                    and r_re["credentialVersion"] == rb2["credentialVersion"]
                    and len(pa_re) == 0
                    and (after_re - before_re) == 0
                    and "credential_revoked" in err_re
                )
                # Explicit rotate / re-auth via POST /api/routes/credentials
                c_rot, b_rot = srv_re.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1",
                    "version": r_re["version"],
                    "action": "set",
                    "apiKey": "sk-p1-fake-legacy-rotated-v3",
                })
                assert c_rot == 200
                # Save non-credential preference again with empty apiKey
                _, st_get2 = srv_re.request("GET", "/api/settings")
                pref_cfg2 = dict(st_get2["settings"])
                pref_cfg2["cacheTtlSeconds"] = 9000
                pref_cfg2["apiKey"] = ""
                c_ps2, _ = srv_re.request("POST", "/api/settings", pref_cfg2)
                assert c_ps2 == 200
            finally:
                srv_re.stop()

            srv_rot = TavernInstance(binary, d3a)
            srv_rot.start()
            try:
                _, rstate_rot = srv_rot.request("GET", "/api/routes")
                r_rot = rstate_rot["routes"][0]
                up_a.reset("simple")
                before_rot = count_assistant_turns(d3a, sess_id)
                sc_rot, evs_rot, raw_rot = srv_rot.chat_stream(sess_id, "After rotate + pref save + restart")
                after_rot = count_assistant_turns(d3a, sess_id)
                pa_rot = up_a.snapshot()
                rot_auth_ok = len(pa_rot) == 1 and pa_rot[0].auth_header == "Bearer sk-p1-fake-legacy-rotated-v3"
                rot_ok = (
                    stayed_revoked_after_restart
                    and r_rot["credentialStatus"] == "configured"
                    and r_rot["credentialVersion"] == b_rot["credentialVersion"]
                    and sc_rot == 200
                    and rot_auth_ok
                    and (after_rot - before_rot) == 1
                )
                reports.append(CaseReport(
                    case_id="G3-3b-Rotated-PrefSave-Restart-NoRevert",
                    group="G3",
                    run_path="direct/http restart + credentials(set) + settings(cacheTtl=9000) + restart + chat",
                    expected_a=1, actual_a=len(pa_rot),
                    expected_b=0, actual_b=0,
                    auth_matched=rot_auth_ok,
                    target_error=extract_sse_error(evs_rot, raw_rot),
                    assistant_commit_delta=after_rot - before_rot,
                    passed=rot_ok,
                    detail="Revoked survived restart; rotated key & credentialVersion survived pref save + restart",
                ))
            finally:
                srv_rot.stop()

        # --- Review Round 2 #1: All 4 non-credential endpoints (presets upload/entries/delete + default persona)
        #     must NOT resurrect revoked key A or revert rotated key B (including after restart). ---
        with tempfile.TemporaryDirectory(prefix="p1-r2-noncred-") as tmp:
            d_nc = Path(tmp)
            create_legacy_db(d_nc, {
                "runtimeMode": "direct",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-r2-old-key-A",
                "defaultModel": "r2-model",
                "models": ["r2-model"],
            })
            srv_nc = TavernInstance(binary, d_nc)
            srv_nc.start()
            try:
                sess_nc = seed_card_and_session(d_nc)
                _, r0_body = srv_nc.request("GET", "/api/routes")
                r0 = r0_body["routes"][0]
                # Revoke key A
                c_rv, b_rv = srv_nc.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1",
                    "version": r0["version"],
                    "action": "revoke",
                })
                assert c_rv == 200
                rev_ver = b_rv["credentialVersion"]

                def run_all_4_noncred_ops(inst: TavernInstance, tag: str) -> None:
                    c1, _ = inst.upload_preset(f"r2-{tag}.json", {
                        "prompts": [{"identifier": "main", "name": "Main", "role": "system", "content": f"style {tag}", "enabled": True}],
                        "prompt_order": [{"order": [{"identifier": "main", "enabled": True}]}],
                        "temperature": 0.9,
                    })
                    assert c1 == 200, f"presets/upload failed: {c1}"
                    c2, _ = inst.request("POST", "/api/presets/entries", {
                        "name": f"r2-{tag}",
                        "entries": [{"identifier": "main", "name": "Main", "role": "system", "content": f"edited {tag}", "enabled": True}],
                    })
                    assert c2 == 200, f"presets/entries failed: {c2}"
                    c3, _ = inst.request("DELETE", f"/api/presets?name=r2-{tag}")
                    assert c3 == 200, f"DELETE presets failed: {c3}"
                    c4, _ = inst.request("POST", "/api/personas", {
                        "id": f"p-r2-{tag}",
                        "name": f"Player-{tag}",
                        "description": f"Persona {tag}",
                        "isDefault": True,
                    })
                    assert c4 == 200, f"POST personas failed: {c4}"

                run_all_4_noncred_ops(srv_nc, "revoked")
                _, r_after_rev_ops = srv_nc.request("GET", "/api/routes")
                r_rev_now = r_after_rev_ops["routes"][0]
                up_a.reset("simple")
                before_nc_rev = count_assistant_turns(d_nc, sess_nc)
                _, evs_nc_rev, raw_nc_rev = srv_nc.chat_stream(sess_nc, "After 4 non-cred ops while revoked")
                after_nc_rev = count_assistant_turns(d_nc, sess_nc)
                pa_nc_rev = up_a.snapshot()
                err_nc_rev = extract_sse_error(evs_nc_rev, raw_nc_rev)
                rev_ops_ok = (
                    r_rev_now["credentialStatus"] == "revoked"
                    and r_rev_now["credentialVersion"] == rev_ver
                    and len(pa_nc_rev) == 0
                    and (after_nc_rev - before_nc_rev) == 0
                    and "credential_revoked" in err_nc_rev
                )

                # Rotate to key B, run all 4 non-cred ops, then restart & send
                c_rt, b_rt = srv_nc.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1",
                    "version": r_rev_now["version"],
                    "action": "set",
                    "apiKey": "sk-p1-r2-new-key-B",
                })
                assert c_rt == 200
                rot_ver = b_rt["credentialVersion"]
                run_all_4_noncred_ops(srv_nc, "rotated")
            finally:
                srv_nc.stop()

            srv_nc2 = TavernInstance(binary, d_nc)
            srv_nc2.start()
            try:
                _, r_after_rot = srv_nc2.request("GET", "/api/routes")
                r_rot_now = r_after_rot["routes"][0]
                up_a.reset("simple")
                before_nc_rot = count_assistant_turns(d_nc, sess_nc)
                sc_nc_rot, evs_nc_rot, raw_nc_rot = srv_nc2.chat_stream(sess_nc, "After 4 non-cred ops + restart on rotated B")
                after_nc_rot = count_assistant_turns(d_nc, sess_nc)
                pa_nc_rot = up_a.snapshot()
                rot_auth_b = len(pa_nc_rot) == 1 and pa_nc_rot[0].auth_header == "Bearer sk-p1-r2-new-key-B"
                no_key_b_in_legacy = "sk-p1-r2-new-key-B" not in read_app_settings_raw(d_nc)
                nc_ok = (
                    rev_ops_ok
                    and r_rot_now["credentialStatus"] == "configured"
                    and r_rot_now["credentialVersion"] == rot_ver
                    and sc_nc_rot == 200
                    and rot_auth_b
                    and (after_nc_rot - before_nc_rot) == 1
                    and no_key_b_in_legacy
                )
                reports.append(CaseReport(
                    case_id="G3-3b-NonCredOps-RevokeRotate-NoResurrect",
                    group="G3",
                    run_path="direct/http revoke/rotate + 4 preset/persona ops + restart + chat",
                    expected_a=1, actual_a=len(pa_nc_rev) + len(pa_nc_rot),
                    expected_b=0, actual_b=0,
                    auth_matched=rot_auth_b,
                    target_error=err_nc_rev,
                    assistant_commit_delta=(after_nc_rev - before_nc_rev) + (after_nc_rot - before_nc_rot),
                    passed=nc_ok,
                    detail="All 4 preset/persona ops kept revoked(0 pkts/0 commits) and rotated B(1 pkt/1 commit, ver unchanged, no app_settings writeback)",
                ))
            finally:
                srv_nc2.stop()

        # --- Review Round 2 #2: Legacy POST /api/settings/models without apiKey on migrated rt_legacy_v1
        #     must fail closed on revoke (0 pkts, no anonymous downgrade) and use B (never A) after rotate. ---
        with tempfile.TemporaryDirectory(prefix="p1-r2-settings-models-") as tmp:
            d_sm = Path(tmp)
            create_legacy_db(d_sm, {
                "runtimeMode": "direct",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-r2-sm-old-A",
                "defaultModel": "r2-sm-model",
                "models": ["r2-sm-model"],
            })
            srv_sm = TavernInstance(binary, d_sm)
            srv_sm.start()
            try:
                _, rs_sm = srv_sm.request("GET", "/api/routes")
                r_sm = rs_sm["routes"][0]
                # 1) Revoke -> POST /api/settings/models (no apiKey) BEFORE any preset/persona ops -> 400 credential_revoked, 0 pkts
                c_rv, _ = srv_sm.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1",
                    "version": r_sm["version"],
                    "action": "revoke",
                })
                assert c_rv == 200
                up_a.reset("simple")
                c_m_rev, b_m_rev = srv_sm.request("POST", "/api/settings/models", {
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                })
                pa_sm_rev = up_a.snapshot()
                err_sm_rev = str(b_m_rev.get("error", "")) if isinstance(b_m_rev, dict) else str(b_m_rev)

                # 2) Rotate to B -> POST /api/settings/models (no apiKey) -> 200, sends B (never A), app_settings untouched
                _, rs_sm2 = srv_sm.request("GET", "/api/routes")
                c_rt, _ = srv_sm.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1",
                    "version": rs_sm2["routes"][0]["version"],
                    "action": "set",
                    "apiKey": "sk-p1-r2-sm-new-B",
                })
                assert c_rt == 200
                up_a.reset("simple")
                c_m_rot, b_m_rot = srv_sm.request("POST", "/api/settings/models", {
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                })
                pa_sm_rot = up_a.snapshot()
                rot_sm_auth = len(pa_sm_rot) == 1 and pa_sm_rot[0].auth_header == "Bearer sk-p1-r2-sm-new-B"
                no_sm_b_writeback = "sk-p1-r2-sm-new-B" not in read_app_settings_raw(d_sm)
                sm_ok = (
                    c_m_rev == 400
                    and ("credential_revoked" in err_sm_rev or "credential_required" in err_sm_rev)
                    and len(pa_sm_rev) == 0
                    and c_m_rot == 200
                    and rot_sm_auth
                    and no_sm_b_writeback
                )
                reports.append(CaseReport(
                    case_id="G2-2d-LegacySettingsModels-RevokeRotate-Isolated",
                    group="G2",
                    run_path="http POST /api/settings/models (no key) after revoke & rotate",
                    expected_a=1, actual_a=len(pa_sm_rev) + len(pa_sm_rot),
                    expected_b=0, actual_b=0,
                    auth_matched=rot_sm_auth,
                    target_error=f"{c_m_rev}:{err_sm_rev}",
                    assistant_commit_delta=0,
                    passed=sm_ok,
                    detail="Revoked /api/settings/models=400/0 pkts; rotated=200 with B only, no app_settings writeback",
                ))
            finally:
                srv_sm.stop()

        # --- Review Round 2 #3: Manual pi/auth.json preservation (Case 1: auth.json only without models.json;
        #     Case 2: managed boot -> manual edit of auth.json -> restart/save) ---
        with tempfile.TemporaryDirectory(prefix="p1-r2-manual-auth1-") as tmp:
            d_ma1 = Path(tmp)
            create_legacy_db(d_ma1, {
                "runtimeMode": "pi_rpc",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-r2-managed-a1",
                "defaultModel": "org/m1",
                "models": ["org/m1"],
            })
            (d_ma1 / "pi").mkdir(parents=True, exist_ok=True)
            manual_auth1_bytes = b'{\n  "manual-synth-only": {"type": "api_key", "key": "sk-manual-only-entry"}\n}\n'
            auth1_path = d_ma1 / "pi" / "auth.json"
            auth1_path.write_bytes(manual_auth1_bytes)
            sha1_before = sha256_bytes(manual_auth1_bytes)
            srv_ma1 = TavernInstance(binary, d_ma1, runtime_dir=runtime_dir)
            srv_ma1.start()
            try:
                c_ma1, b_ma1 = srv_ma1.request("GET", "/api/routes")
                c_st1, b_st1 = srv_ma1.request("GET", "/api/settings")
            finally:
                srv_ma1.stop()
            sha1_after = sha256_bytes(auth1_path.read_bytes()) if auth1_path.exists() else ""
            models1_absent = not (d_ma1 / "pi" / "models.json").exists()
            ma1_ok = (
                c_ma1 == 200 and c_st1 == 200
                and b_ma1.get("piModelsConfig") == "manual"
                and b_st1.get("piModelsConfig") == "manual"
                and sha1_before == sha1_after
                and models1_absent
            )
            reports.append(CaseReport(
                case_id="G3-3d-ManualPiAuthOnly-Preserved",
                group="G3",
                run_path="pi_rpc/http startup with manual pi/auth.json & no models.json",
                expected_a=0, actual_a=0,
                expected_b=0, actual_b=0,
                auth_matched=True,
                target_error="" if ma1_ok else f"cfg={b_ma1.get('piModelsConfig')}",
                assistant_commit_delta=0,
                passed=ma1_ok,
                detail="Manual pi/auth.json without models.json preserved byte-for-byte; models.json not created",
            ))

        with tempfile.TemporaryDirectory(prefix="p1-r2-manual-auth2-") as tmp:
            d_ma2 = Path(tmp)
            create_legacy_db(d_ma2, {
                "runtimeMode": "pi_rpc",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-r2-managed-a2",
                "defaultModel": "org/m2",
                "models": ["org/m2"],
            })
            # First boot creates managed models.json + auth.json + v2 marker
            srv_ma2_a = TavernInstance(binary, d_ma2, runtime_dir=runtime_dir)
            srv_ma2_a.start()
            try:
                c_init, b_init = srv_ma2_a.request("GET", "/api/routes")
                assert c_init == 200 and b_init.get("piModelsConfig") == "managed"
            finally:
                srv_ma2_a.stop()
            models2_path = d_ma2 / "pi" / "models.json"
            auth2_path = d_ma2 / "pi" / "auth.json"
            models2_sha_before = sha256_bytes(models2_path.read_bytes())
            # User manually edits ONLY auth.json, leaving models.json and marker untouched
            edited_auth2_bytes = b'{\n  "manual-edited-after-boot": {"type": "api_key", "key": "sk-manual-edited-entry"}\n}\n'
            auth2_path.write_bytes(edited_auth2_bytes)
            auth2_sha_before = sha256_bytes(edited_auth2_bytes)
            # Restart -> must classify manual and preserve BOTH files byte-for-byte
            srv_ma2_b = TavernInstance(binary, d_ma2, runtime_dir=runtime_dir)
            srv_ma2_b.start()
            try:
                c_ma2, b_ma2 = srv_ma2_b.request("GET", "/api/routes")
                # Even rotating credential (advancing SQLite V_db) must still preserve manual auth.json
                r_ma2 = b_ma2["routes"][0]
                c_rot2, _ = srv_ma2_b.request("POST", "/api/routes/credentials", {
                    "routeId": "rt_legacy_v1",
                    "version": r_ma2["version"],
                    "action": "set",
                    "apiKey": "sk-p1-r2-managed-a2-rot",
                })
                assert c_rot2 == 200
            finally:
                srv_ma2_b.stop()
            auth2_sha_after = sha256_bytes(auth2_path.read_bytes())
            models2_sha_after = sha256_bytes(models2_path.read_bytes())
            ma2_ok = (
                c_ma2 == 200
                and b_ma2.get("piModelsConfig") == "manual"
                and auth2_sha_before == auth2_sha_after
                and models2_sha_before == models2_sha_after
            )
            reports.append(CaseReport(
                case_id="G3-3d-ManualPiAuthEdited-Preserved",
                group="G3",
                run_path="pi_rpc/http managed boot -> manual auth.json edit -> restart + save",
                expected_a=0, actual_a=0,
                expected_b=0, actual_b=0,
                auth_matched=True,
                target_error="" if ma2_ok else f"cfg={b_ma2.get('piModelsConfig')}",
                assistant_commit_delta=0,
                passed=ma2_ok,
                detail="Manually edited pi/auth.json & models.json preserved byte-for-byte across restart and route mutation",
            ))

        # --- Review Round 2 #4: Self-check for validate_dual_pi_models_response (ensures wrong bindings fail) ---
        good_dual = {
            "models": ["pt-rt-rt_a/shared-m", "pt-rt-rt_b/shared-m"],
            "piModels": [
                {"id": "pt-rt-rt_a/shared-m", "provider": "pt-rt-rt_a", "modelId": "shared-m", "routeId": "rt_a"},
                {"id": "pt-rt-rt_b/shared-m", "provider": "pt-rt-rt_b", "modelId": "shared-m", "routeId": "rt_b"},
            ],
        }
        bad_swapped = {
            "models": ["pt-rt-rt_a/shared-m", "pt-rt-rt_b/shared-m"],
            "piModels": [
                {"id": "pt-rt-rt_a/shared-m", "provider": "pt-rt-rt_a", "modelId": "shared-m", "routeId": "rt_b"},
                {"id": "pt-rt-rt_b/shared-m", "provider": "pt-rt-rt_b", "modelId": "shared-m", "routeId": "rt_a"},
            ],
        }
        bad_raw_model = {
            "models": ["pt-rt-rt_a/shared-m", "pt-rt-rt_b/shared-m"],
            "piModels": [
                {"id": "pt-rt-rt_a/shared-m", "provider": "pt-rt-rt_a", "modelId": "wrong-m", "routeId": "rt_a"},
                {"id": "pt-rt-rt_b/shared-m", "provider": "pt-rt-rt_b", "modelId": "shared-m", "routeId": "rt_b"},
            ],
        }
        bad_dup_count = {
            "models": ["pt-rt-rt_a/shared-m", "pt-rt-rt_a/shared-m"],
            "piModels": [
                {"id": "pt-rt-rt_a/shared-m", "provider": "pt-rt-rt_a", "modelId": "shared-m", "routeId": "rt_a"},
                {"id": "pt-rt-rt_a/shared-m", "provider": "pt-rt-rt_a", "modelId": "shared-m", "routeId": "rt_a"},
            ],
        }
        val_ok = (
            validate_dual_pi_models_response(good_dual, "rt_a", "rt_b", "shared-m")[0] is True
            and validate_dual_pi_models_response(bad_swapped, "rt_a", "rt_b", "shared-m")[0] is False
            and validate_dual_pi_models_response(bad_raw_model, "rt_a", "rt_b", "shared-m")[0] is False
            and validate_dual_pi_models_response(bad_dup_count, "rt_a", "rt_b", "shared-m")[0] is False
        )
        reports.append(CaseReport(
            case_id="G1-Pi-DualSameModel-Validator-SelfCheck",
            group="G1",
            run_path="unit check validate_dual_pi_models_response (good + 3 wrong-binding negatives)",
            expected_a=0, actual_a=0,
            expected_b=0, actual_b=0,
            auth_matched=True,
            target_error="" if val_ok else "validator_selfcheck_failed",
            assistant_commit_delta=0,
            passed=val_ok,
            detail="Verified (routeId, provider, modelId, composite id) exact binding and rejection of swapped/wrong/duplicate bindings",
        ))

        # --- Case 3c-1: Legacy managed Pi modelsSource="" + unresolved summary + switch main model ---
        with tempfile.TemporaryDirectory(prefix="p1-g3-ms-empty-") as tmp:
            d3m = Path(tmp)
            create_legacy_db(d3m, {
                "runtimeMode": "pi_rpc",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-fake-legacy-ms0",
                "defaultModel": "org/model",
                "models": ["org/model", "org/model-2", "other/ext-4"],
                "modelsSource": "",
                "summaryModel": "other/sum",
                "magicContextEnabled": True,
                "hotWindowTurns": 2,
                "rollupChunkTurns": 2,
                "cacheTtlSeconds": 1,
            })
            srv = TavernInstance(binary, d3m, runtime_dir=runtime_dir)
            srv.start()
            try:
                # Seed session with old assistant turn timestamp to trigger deferred auto-archive rollup
                old_ms = int(time.time() * 1000) - 3600_000
                sess_id = seed_card_and_session(d3m, extra_turns=6, old_assistant_ms=old_ms)
                c, body = srv.request("GET", "/api/routes")
                assert c == 200
                r0 = body["routes"][0]
                sel = body["activeSelection"]
                model_ids = [m["id"] for m in r0.get("modelOverrides", {}).get("models", [])]
                mig_ok = (
                    r0["defaultModel"] == "model"
                    and sel["modelId"] == "model"
                    and "model-2" in model_ids
                    and "ext-4" not in model_ids
                    and "other/ext-4" not in model_ids
                    and sel["summaryStatus"] == "unresolved"
                    and sel["summaryUnresolvedRaw"] == "other/sum"
                )
                # Switch main model WITHOUT summaryMode -> unresolved must persist
                c_sel, b_sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": body["configVersion"],
                    "routeId": "rt_legacy_v1",
                    "modelId": "model-2",
                })
                assert c_sel == 200
                sel_kept_unresolved = (
                    b_sel["activeSelection"]["modelId"] == "model-2"
                    and b_sel["activeSelection"]["summaryStatus"] == "unresolved"
                    and b_sel["activeSelection"]["summaryUnresolvedRaw"] == "other/sum"
                )

                # Manual summary rollup (in pi_rpc mode) -> MUST fail closed with 0 outbound packets
                up_a.reset("simple")
                c_roll, b_roll = srv.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                roll_err = str(b_roll.get("error", "")) if isinstance(b_roll, dict) else str(b_roll)
                roll_pkts = len(up_a.snapshot())
                ch_after_manual = count_chapters(d3m, sess_id)
            finally:
                srv.stop()

            # --- Case 4a: Double upgrade idempotency on same migrated DB (before adding aux route) ---
            srv2 = TavernInstance(binary, d3m, runtime_dir=runtime_dir)
            srv2.start()
            try:
                c2, body2 = srv2.request("GET", "/api/routes")
                ok2 = (
                    c2 == 200
                    and len(body2["routes"]) == 1
                    and body2["routes"][0]["defaultModel"] == "model"
                    and body2["activeSelection"]["modelId"] == "model-2"
                    and body2["activeSelection"]["summaryStatus"] == "unresolved"
                    and body2["activeSelection"]["summaryUnresolvedRaw"] == "other/sum"
                )
                reports.append(CaseReport(
                    case_id="G4-4a-DoubleUpgrade-Idempotent",
                    group="G4",
                    run_path="http restart + GET /api/routes",
                    expected_a=0, actual_a=0,
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error="",
                    assistant_commit_delta=0,
                    passed=ok2,
                    detail="Second boot is strict no-op: 1 route, model unsplit, summary unresolved",
                ))

                # Now verify live main chat + deferred auto-archive rollup (0 summary pkts, 0 chapters)
                if not runtime_dir:
                    switch_to_direct_preserving_routes(srv2, up_b.base_url)
                up_a.reset("simple")
                before = count_assistant_turns(d3m, sess_id)
                sc, evs, raw = srv2.chat_stream(sess_id, "Main chat while summary unresolved")
                after = count_assistant_turns(d3m, sess_id)
                pa = up_a.snapshot()
                ch_after_auto = count_chapters(d3m, sess_id)
                auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-legacy-ms0" and pa[0].model == "model-2"
                ok = (
                    mig_ok and sel_kept_unresolved
                    and c_roll == 400 and "other/sum" in roll_err and roll_pkts == 0
                    and ch_after_manual == 0 and ch_after_auto == 0
                    and sc == 200 and auth_ok and (after - before) == 1
                )
                reports.append(CaseReport(
                    case_id="G3-3c1-LegacyManaged-EmptySource-UnresolvedSummary",
                    group="G3",
                    run_path=("pi_rpc/http" if runtime_dir else "direct-after-pi-mig/http") + " rollup + select + chat/stream",
                    expected_a=1, actual_a=roll_pkts + len(pa),
                    expected_b=0, actual_b=0,
                    auth_matched=auth_ok,
                    target_error=f"{c_roll}:{roll_err}",
                    assistant_commit_delta=after - before,
                    passed=ok,
                    detail="Manual & auto rollup=0 pkts/0 chapters; main chat on model-2=1 pkt/1 commit",
                ))
            finally:
                srv2.stop()

        # --- Case 3c-2: Legacy managed Pi modelsSource="upstream" preserves opaque org/model ---
        with tempfile.TemporaryDirectory(prefix="p1-g3-ms-up-") as tmp:
            d3u = Path(tmp)
            create_legacy_db(d3u, {
                "runtimeMode": "pi_rpc",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-fake-legacy-up",
                "defaultModel": "org/model",
                "models": ["org/model", "other/ext-4"],
                "modelsSource": "upstream",
                "summaryModel": "other/sum",
            })
            srv = TavernInstance(binary, d3u, runtime_dir=runtime_dir)
            srv.start()
            try:
                sess_id = seed_card_and_session(d3u)
                c, body = srv.request("GET", "/api/routes")
                r0 = body["routes"][0]
                sel = body["activeSelection"]
                model_ids = [m["id"] for m in r0.get("modelOverrides", {}).get("models", [])]
                mig_ok = (
                    r0["defaultModel"] == "org/model"
                    and sel["modelId"] == "org/model"
                    and "other/ext-4" in model_ids
                    and sel["summaryStatus"] == "unresolved"
                    and sel["summaryUnresolvedRaw"] == "other/sum"
                )
                if not runtime_dir:
                    switch_to_direct_preserving_routes(srv, up_b.base_url)
                up_a.reset("simple")
                before = count_assistant_turns(d3u, sess_id)
                sc, _, _ = srv.chat_stream(sess_id, "Upstream opaque model test")
                after = count_assistant_turns(d3u, sess_id)
                pa = up_a.snapshot()
                auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-legacy-up" and pa[0].model == "org/model"
                reports.append(CaseReport(
                    case_id="G3-3c2-LegacyManaged-UpstreamSource-OpaqueModel",
                    group="G3",
                    run_path=("pi_rpc/http" if runtime_dir else "direct-after-pi-mig/http") + " GET /api/routes + chat/stream",
                    expected_a=1, actual_a=len(pa),
                    expected_b=0, actual_b=0,
                    auth_matched=auth_ok,
                    target_error="",
                    assistant_commit_delta=after - before,
                    passed=(mig_ok and sc == 200 and auth_ok and (after - before) == 1),
                    detail="Opaque org/model & other/ext-4 preserved, summary unresolved",
                ))
            finally:
                srv.stop()

        # --- Case 3d: Manual Pi models.json preserved byte-for-byte ---
        with tempfile.TemporaryDirectory(prefix="p1-g3-manual-") as tmp:
            d3man = Path(tmp)
            create_legacy_db(d3man, {
                "runtimeMode": "pi_rpc",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-fake-legacy-man",
                "defaultModel": "org/model",
                "modelsSource": "",
            })
            pi_dir = d3man / "pi"
            pi_dir.mkdir(parents=True, exist_ok=True)
            manual_bytes = b'{"providers":{"custom-hand":{"api":"openai-completions","models":[{"id":"hand-1"}]}}}\n'
            manual_file = pi_dir / "models.json"
            manual_file.write_bytes(manual_bytes)
            before_sha = sha256_bytes(manual_bytes)

            srv = TavernInstance(binary, d3man)
            srv.start()
            try:
                c, body = srv.request("GET", "/api/routes")
                after_sha = sha256_bytes(manual_file.read_bytes())
                marker_exists = (d3man / "pi-models-managed.json").exists()
                ok = c == 200 and body.get("piModelsConfig") == "manual" and before_sha == after_sha and not marker_exists
                reports.append(CaseReport(
                    case_id="G3-3d-ManualPiModels-Preserved",
                    group="G3",
                    run_path="http GET /api/routes (manual pi/models.json)",
                    expected_a=0, actual_a=0,
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error="",
                    assistant_commit_delta=0,
                    passed=ok,
                    detail="manual pi/models.json SHA-256 unchanged, no managed marker written",
                ))
            finally:
                srv.stop()

        # =====================================================================
        # GROUP 4: BP-2/BP-3/BP-5 crash recovery & Pre-Recovery Fail-Closed,
        #          downgrade + re-upgrade, concurrent stale-version writes
        # =====================================================================
        with tempfile.TemporaryDirectory(prefix="p1-g4-") as tmp:
            d4 = Path(tmp)
            create_legacy_db(d4, {
                "runtimeMode": "pi_rpc",
                "providerType": "openai",
                "baseUrl": up_a.base_url,
                "apiKey": "sk-p1-fake-legacy-g4",
                "defaultModel": "legacy-model",
                "modelsSource": "",
            })
            srv = TavernInstance(binary, d4)
            srv.start()
            try:
                sess_id = seed_card_and_session(d4)
                _, rstate = srv.request("GET", "/api/routes")
                cv = rstate["configVersion"]
                # Create Route B (triggers managed projection creation!)
                c, rb = srv.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "G4 Route B",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_b.base_url,
                    "authMode": "required",
                    "defaultModel": "g4-model-b",
                    "apiKey": "sk-p1-fake-g4-b",
                })
                assert c == 200
                route_b = rb["route"]["routeId"]
                cv = rb["configVersion"]
                # Snapshot V_old projection files (before selecting/updating)
                models_path = d4 / "pi" / "models.json"
                auth_path = d4 / "pi" / "auth.json"
                marker_path = d4 / "pi-models-managed.json"
                old_models_bytes = models_path.read_bytes()
                old_auth_bytes = auth_path.read_bytes()
                old_marker_bytes = marker_path.read_bytes()

                # Now rotate Route B key and select Route B -> SQLite at V_new
                _, rstate = srv.request("GET", "/api/routes")
                rb_view = [r for r in rstate["routes"] if r["routeId"] == route_b][0]
                c, rot = srv.request("POST", "/api/routes/credentials", {
                    "routeId": route_b,
                    "version": rb_view["version"],
                    "action": "set",
                    "apiKey": "sk-p1-fake-g4-b-v2",
                })
                assert c == 200
                cv = rot["configVersion"]
                c, sel = srv.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": route_b,
                    "modelId": "g4-model-b",
                })
                assert c == 200
                new_models_bytes = models_path.read_bytes()
                new_auth_bytes = auth_path.read_bytes()
                new_marker_bytes = marker_path.read_bytes()

                # --- Case 4d: Concurrent stale-version writes (2 windows) ---
                _, rstate_c = srv.request("GET", "/api/routes")
                stale_cv = rstate_c["configVersion"]
                rb_view = [r for r in rstate_c["routes"] if r["routeId"] == route_b][0]
                stale_ver = rb_view["version"]

                def create_worker(idx: int) -> tuple[int, Any]:
                    return srv.request("POST", "/api/routes", {
                        "configVersion": stale_cv,
                        "displayName": f"Concurrent {idx}",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_a.base_url,
                        "authMode": "required",
                        "defaultModel": "m-conc",
                    })

                with concurrent.futures.ThreadPoolExecutor(max_workers=2) as ex:
                    futs = [ex.submit(create_worker, 1), ex.submit(create_worker, 2)]
                    res_list = [f.result() for f in futs]
                codes_c = sorted(r[0] for r in res_list)
                errs_c = [r[1].get("error", "") for r in res_list if r[0] != 200 and isinstance(r[1], dict)]

                def put_worker(idx: int) -> tuple[int, Any]:
                    return srv.request("PUT", "/api/routes", {
                        "routeId": route_b,
                        "version": stale_ver,
                        "displayName": f"G4 Route B {idx}",
                    })

                with concurrent.futures.ThreadPoolExecutor(max_workers=2) as ex:
                    futs2 = [ex.submit(put_worker, 1), ex.submit(put_worker, 2)]
                    res_list2 = [f.result() for f in futs2]
                codes_p = sorted(r[0] for r in res_list2)
                errs_p = [r[1].get("error", "") for r in res_list2 if r[0] != 200 and isinstance(r[1], dict)]

                ok_conc = (
                    codes_c == [200, 409] and errs_c == ["revision_conflict"]
                    and codes_p == [200, 409] and errs_p == ["revision_conflict"]
                )
                reports.append(CaseReport(
                    case_id="G4-4d-ConcurrentStaleWrites-409",
                    group="G4",
                    run_path="http 2x concurrent POST /api/routes & PUT /api/routes",
                    expected_a=0, actual_a=0,
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error="409:revision_conflict",
                    assistant_commit_delta=0,
                    passed=ok_conc,
                    detail=f"POST={codes_c} PUT={codes_p}",
                ))

                # Re-capture current valid projection after concurrent writes
                new_models_bytes = models_path.read_bytes()
                new_auth_bytes = auth_path.read_bytes()
                new_marker_bytes = marker_path.read_bytes()
            finally:
                srv.stop()

            # --- Case 4b-1: BP-2 crash + cross-platform deterministic fault injection -> Pre-Recovery Fail-Closed (0 outbound) ---
            models_path.write_bytes(old_models_bytes)
            marker_path.write_bytes(old_marker_bytes)
            # Place BOTH an owned dead-PID orphan tmp file (must be cleaned) AND non-managed user .tmp files (must stay byte-identical).
            tmp_leftover = d4 / "pi" / "models.json.pt-proj.99999999.deadbeef0123.tmp"
            tmp_leftover.write_bytes(b"partial-owned-orphan")
            user_root_tmp = d4 / "notes.tmp"
            user_pi_tmp = d4 / "pi" / "draft.tmp"
            user_root_bytes = b"user-notes-must-survive"
            user_pi_bytes = b"user-draft-must-survive"
            user_root_tmp.write_bytes(user_root_bytes)
            user_pi_tmp.write_bytes(user_pi_bytes)

            # Replace pi/auth.json with a non-empty directory so atomic rename fails deterministically on Windows, Linux, and macOS.
            if auth_path.exists():
                auth_path.unlink()
            (auth_path / "obstruction").mkdir(parents=True, exist_ok=True)
            srv_ro = TavernInstance(binary, d4, runtime_dir=runtime_dir)
            try:
                srv_ro.start()
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(d4, sess_id)
                sc, evs, raw = srv_ro.chat_stream(sess_id, "Must block before BP-2 recovery")
                after = count_assistant_turns(d4, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                err_msg = extract_sse_error(evs, raw)
                ok_ro = (
                    len(pa) == 0 and len(pb) == 0
                    and (after - before) == 0
                    and err_msg == "projection_sync_pending"
                    and str(d4) not in err_msg
                )
                reports.append(CaseReport(
                    case_id="G4-4b1-BP2-PreRecovery-FailClosed",
                    group="G4",
                    run_path="pi_rpc/http POST /api/chat/stream (BP-2 deterministic fault)",
                    expected_a=0, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=True,
                    target_error=err_msg,
                    assistant_commit_delta=after - before,
                    passed=ok_ro,
                    detail="Stale BP-2 projection with deterministic write obstruction blocked outbound (0 pkts, 0 commit, 0 path leak)",
                ))
            finally:
                srv_ro.stop()
                if auth_path.is_dir():
                    shutil.rmtree(auth_path)
                # Restore stale BP-2 state cleanly before G4-4b2 recovery run.
                models_path.write_bytes(old_models_bytes)
                auth_path.write_bytes(old_auth_bytes)
                marker_path.write_bytes(old_marker_bytes)
                tmp_leftover.write_bytes(b"partial-owned-orphan")

            # --- Case 4b-2: BP-2 recovery on restart -> owned orphan .tmp cleaned, user .tmp preserved, projection & outbound consistent ---
            srv_bp2 = TavernInstance(binary, d4, runtime_dir=runtime_dir)
            srv_bp2.start()
            try:
                c, body = srv_bp2.request("GET", "/api/routes")
                tmp_cleaned = not tmp_leftover.exists()
                user_tmps_preserved = (
                    user_root_tmp.exists() and user_root_tmp.read_bytes() == user_root_bytes
                    and user_pi_tmp.exists() and user_pi_tmp.read_bytes() == user_pi_bytes
                )
                marker_v2 = json.loads(marker_path.read_text(encoding="utf-8"))
                reconciled_ok = (
                    c == 200
                    and body["piModelsConfig"] == "managed"
                    and tmp_cleaned
                    and user_tmps_preserved
                    and marker_v2["version"] == 2
                    and marker_v2["configVersion"] == body["configVersion"]
                    and sha256_bytes(models_path.read_bytes()) == marker_v2["modelsSha256"]
                )
                # Verify projected models.json/auth.json contain Route B's v2 key using Pi's auth.json "key" schema
                auth_proj = json.loads(auth_path.read_text(encoding="utf-8"))
                rb_auth = auth_proj.get(f"pt-rt-{route_b}", {})
                proj_key_ok = rb_auth.get("type") == "api_key" and rb_auth.get("key") == "sk-p1-fake-g4-b-v2" and "apiKey" not in rb_auth
                if not runtime_dir:
                    switch_to_direct_preserving_routes(srv_bp2, up_a.base_url)
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(d4, sess_id)
                sc, evs, raw = srv_bp2.chat_stream(sess_id, "Post BP-2 recovery turn")
                after = count_assistant_turns(d4, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                auth_ok = len(pb) == 1 and pb[0].auth_header == "Bearer sk-p1-fake-g4-b-v2" and pb[0].model == "g4-model-b"
                reports.append(CaseReport(
                    case_id="G4-4b2-BP2-Recovered-ConsistentOutbound",
                    group="G4",
                    run_path=("pi_rpc/http" if runtime_dir else "direct-after-bp2-rec/http") + " restart + GET /api/routes + chat/stream",
                    expected_a=0, actual_a=len(pa),
                    expected_b=1, actual_b=len(pb),
                    auth_matched=auth_ok and proj_key_ok,
                    target_error=extract_sse_error(evs, raw),
                    assistant_commit_delta=after - before,
                    passed=(reconciled_ok and proj_key_ok and sc == 200 and auth_ok and (after - before) == 1),
                    detail="BP-2 recovered: .tmp cleaned, marker v2 & auth.json synced, outbound hit Route B with v2 key",
                ))
                # Restore runtimeMode='pi_rpc' for BP-3 & re-upgrade checks
                if not runtime_dir:
                    _, st_body = srv_bp2.request("GET", "/api/settings")
                    cfg_r = st_body["settings"]
                    cfg_r["runtimeMode"] = "pi_rpc"
                    srv_bp2.request("POST", "/api/settings", cfg_r)
            finally:
                srv_bp2.stop()

            # --- Case 4b-3: BP-3 (projection already V_new, marker still V_old) -> NOT misclassified as manual ---
            marker_path.write_bytes(old_marker_bytes)
            srv_bp3 = TavernInstance(binary, d4)
            srv_bp3.start()
            try:
                c, body = srv_bp3.request("GET", "/api/routes")
                marker_v2 = json.loads(marker_path.read_text(encoding="utf-8"))
                bp3_ok = (
                    c == 200
                    and body["piModelsConfig"] == "managed"
                    and marker_v2["configVersion"] == body["configVersion"]
                )
                reports.append(CaseReport(
                    case_id="G4-4b3-BP3-PendingMarker-NotManual",
                    group="G4",
                    run_path="http restart + GET /api/routes (BP-3)",
                    expected_a=0, actual_a=0,
                    expected_b=0, actual_b=0,
                    auth_matched=True,
                    target_error="",
                    assistant_commit_delta=0,
                    passed=bp3_ok,
                    detail="BP-3 recognized as managed_pending_marker -> recovered to managed",
                ))
            finally:
                srv_bp3.stop()

            # --- Case 4c: Downgrade check (app_settings['main'] has NO new account key) + v1 marker re-upgrade ---
            conn = sqlite3.connect(str(d4 / "pi-tavern.db"))
            try:
                raw_main = conn.execute("SELECT value FROM app_settings WHERE key = 'main'").fetchone()[0]
            finally:
                conn.close()
            no_new_key_leak = (
                "sk-p1-fake-g4-b" not in raw_main
                and "sk-p1-fake-g4-b-v2" not in raw_main
                and "sk-p1-fake-legacy-g4" in raw_main
            )
            # Simulate old binary writing v1 managed projection & v1 marker
            v1_models = b'{"providers":{"tavern":{"api":"openai-completions","models":[{"id":"legacy-model"}]}}}'
            models_path.write_bytes(v1_models)
            marker_path.write_text(json.dumps({"version": 1, "managed": True, "sha256": sha256_bytes(v1_models)}), encoding="utf-8")

            srv_reup = TavernInstance(binary, d4, runtime_dir=runtime_dir)
            srv_reup.start()
            try:
                c, body = srv_reup.request("GET", "/api/routes")
                marker_v2 = json.loads(marker_path.read_text(encoding="utf-8"))
                if not runtime_dir:
                    switch_to_direct_preserving_routes(srv_reup, up_a.base_url)
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(d4, sess_id)
                sc, evs, raw = srv_reup.chat_stream(sess_id, "Post downgrade+reupgrade turn")
                after = count_assistant_turns(d4, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                auth_ok = len(pb) == 1 and pb[0].auth_header == "Bearer sk-p1-fake-g4-b-v2"
                ok_reup = (
                    no_new_key_leak
                    and c == 200
                    and body["piModelsConfig"] == "managed"
                    and marker_v2["version"] == 2
                    and sc == 200 and len(pa) == 0 and auth_ok and (after - before) == 1
                )
                reports.append(CaseReport(
                    case_id="G4-4c-Downgrade-NoKeyLeak-ReUpgrade",
                    group="G4",
                    run_path=("pi_rpc/http" if runtime_dir else "direct-after-reup/http") + " v1->v2 restart + chat/stream",
                    expected_a=0, actual_a=len(pa),
                    expected_b=1, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=extract_sse_error(evs, raw),
                    assistant_commit_delta=after - before,
                    passed=ok_reup,
                    detail="app_settings['main'] free of new account key; v1->v2 recovered; Route B active",
                ))
            finally:
                srv_reup.stop()

        # =====================================================================
        # ROUND 3 REGRESSIONS (always-run formal HTTP, 0 external requests):
        #   1) Cross-route model override ("pt-rt-<routeId>/<model>") identity
        #      binding: active B + override A mid-turn revoke A -> 1 pkt A, 0 B,
        #      0 commit; mid-turn revoke B -> A unaffected (2 pkts, 1 commit);
        #      bidirectional active A + override B; same-route controls.
        #   2) Manual pi/auth.json (re-indent OR add unrelated synthetic entry)
        #      preserved byte-for-byte after restart + rotation, explicitly
        #      reports piModelsConfig=manual/piModelsUpdated=false/尚未生效,
        #      and refuses send before packet 1 (manual_pi_config_out_of_sync,
        #      0 old-key packets, 0 commits) both before and after restart.
        # =====================================================================
        with tempfile.TemporaryDirectory(prefix="p1-cross-route-") as tmp:
            dcr = Path(tmp)
            srv_cr = TavernInstance(binary, dcr)
            srv_cr.start()
            try:
                _, st_set = srv_cr.request("GET", "/api/settings")
                cfg_cr = dict(st_set["settings"])
                cfg_cr["runtimeMode"] = "direct"
                c_mode, _ = srv_cr.request("POST", "/api/settings", cfg_cr)
                assert c_mode == 200, f"set runtimeMode=direct failed: {c_mode}"
                _, st_verify = srv_cr.request("GET", "/api/settings")
                assert st_verify["settings"].get("runtimeMode") == "direct", (
                    f"expected runtimeMode=direct in srv_cr, got {st_verify['settings'].get('runtimeMode')!r}"
                )

                sess_id = seed_card_and_session(dcr)
                _, st0 = srv_cr.request("GET", "/api/routes")
                cv = st0["configVersion"]
                _, ra_resp = srv_cr.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "CrossRoute A",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "same-model",
                    "apiKey": "sk-p1-fake-cr-a-v1",
                })
                ra_id = ra_resp["route"]["routeId"]
                ra_ver = ra_resp["route"]["version"]
                cv = ra_resp["configVersion"]

                _, rb_resp = srv_cr.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "CrossRoute B",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_b.base_url,
                    "authMode": "required",
                    "defaultModel": "same-model",
                    "apiKey": "sk-p1-fake-cr-b-v1",
                })
                rb_id = rb_resp["route"]["routeId"]
                rb_ver = rb_resp["route"]["version"]
                cv = rb_resp["configVersion"]

                # Select B globally, then send old-window override targeting A; revoke A before continuation.
                _, sel_b = srv_cr.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": rb_id,
                    "modelId": "same-model",
                })
                cv = sel_b["configVersion"]

                cr_rev_res: dict[str, Any] = {}

                def cr_revoke_a_hook() -> None:
                    rc, rb = srv_cr.request("POST", "/api/routes/credentials", {
                        "routeId": ra_id,
                        "version": ra_ver,
                        "action": "revoke",
                    })
                    cr_rev_res["code"] = rc
                    cr_rev_res["body"] = rb

                up_a.reset("recall_then_reply", hook=cr_revoke_a_hook)
                up_b.reset("simple")
                before = count_assistant_turns(dcr, sess_id)
                sc, evs, raw = srv_cr.chat_stream(
                    sess_id,
                    "Cross-route old window A while global B",
                    model=f"pt-rt-{ra_id}/same-model",
                )
                after = count_assistant_turns(dcr, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                err_msg = extract_sse_error(evs, raw)
                auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-cr-a-v1"
                ok_cr1 = (
                    cr_rev_res.get("code") == 200
                    and cr_rev_res.get("body", {}).get("credentialStatus") == "revoked"
                    and len(pa) == 1 and len(pb) == 0
                    and auth_ok
                    and (after - before) == 0
                    and "credential_revoked" in err_msg
                )
                reports.append(CaseReport(
                    case_id="G1-CrossRoute-ActiveB-OverrideA-RevokeA",
                    group="G1",
                    run_path="direct/http active=B override=pt-rt-A + credentials(revoke A)",
                    expected_a=1, actual_a=len(pa),
                    expected_b=0, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=err_msg,
                    assistant_commit_delta=after - before,
                    passed=ok_cr1,
                    detail="Active B + override A, mid-turn revoke A: A 1 pkt (v1), B 0, 0 commits",
                ))

                # Control: Active B + override B while A is revoked -> B completes 2 pkts, 1 commit.
                up_a.reset("simple")
                up_b.reset("recall_then_reply")
                before = count_assistant_turns(dcr, sess_id)
                sc, evs, raw = srv_cr.chat_stream(
                    sess_id,
                    "Control active B + override B while A revoked",
                    model=f"pt-rt-{rb_id}/same-model",
                )
                after = count_assistant_turns(dcr, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                auth_ok = len(pb) == 2 and all(p.auth_header == "Bearer sk-p1-fake-cr-b-v1" for p in pb)
                ok_cr_ctrl = sc == 200 and len(pa) == 0 and len(pb) == 2 and auth_ok and (after - before) == 1
                reports.append(CaseReport(
                    case_id="G1-CrossRoute-Control-ActiveB-OverrideB-WhileARevoked",
                    group="G1",
                    run_path="direct/http active=B override=pt-rt-B (A revoked)",
                    expected_a=0, actual_a=len(pa),
                    expected_b=2, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=extract_sse_error(evs, raw),
                    assistant_commit_delta=after - before,
                    passed=ok_cr_ctrl,
                    detail="Control active B + override B while A revoked: B 2 pkts, 1 commit",
                ))

                # Re-authorize A (v2), switch global selection to A, then send override B and mid-turn revoke B.
                _, st_mid = srv_cr.request("GET", "/api/routes")
                ra_ver = next(r["version"] for r in st_mid["routes"] if r["routeId"] == ra_id)
                rb_ver = next(r["version"] for r in st_mid["routes"] if r["routeId"] == rb_id)
                _, set_a = srv_cr.request("POST", "/api/routes/credentials", {
                    "routeId": ra_id,
                    "version": ra_ver,
                    "action": "set",
                    "apiKey": "sk-p1-fake-cr-a-v2",
                })
                cv = set_a["configVersion"]
                _, sel_a = srv_cr.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": ra_id,
                    "modelId": "same-model",
                })
                cv = sel_a["configVersion"]

                cr_rev_b_res: dict[str, Any] = {}

                def cr_revoke_b_hook() -> None:
                    rc, rb = srv_cr.request("POST", "/api/routes/credentials", {
                        "routeId": rb_id,
                        "version": rb_ver,
                        "action": "revoke",
                    })
                    cr_rev_b_res["code"] = rc
                    cr_rev_b_res["body"] = rb

                up_a.reset("simple")
                up_b.reset("recall_then_reply", hook=cr_revoke_b_hook)
                before = count_assistant_turns(dcr, sess_id)
                sc, evs, raw = srv_cr.chat_stream(
                    sess_id,
                    "Bidirectional active A + override B, revoke B",
                    model=f"pt-rt-{rb_id}/same-model",
                )
                after = count_assistant_turns(dcr, sess_id)
                pa, pb = up_a.snapshot(), up_b.snapshot()
                err_msg = extract_sse_error(evs, raw)
                auth_ok = len(pb) == 1 and pb[0].auth_header == "Bearer sk-p1-fake-cr-b-v1"
                ok_cr_bi = (
                    cr_rev_b_res.get("code") == 200
                    and cr_rev_b_res.get("body", {}).get("credentialStatus") == "revoked"
                    and len(pa) == 0 and len(pb) == 1
                    and auth_ok
                    and (after - before) == 0
                    and "credential_revoked" in err_msg
                )
                reports.append(CaseReport(
                    case_id="G1-CrossRoute-Bidirectional-ActiveA-OverrideB-RevokeB",
                    group="G1",
                    run_path="direct/http active=A override=pt-rt-B + credentials(revoke B)",
                    expected_a=0, actual_a=len(pa),
                    expected_b=1, actual_b=len(pb),
                    auth_matched=auth_ok,
                    target_error=err_msg,
                    assistant_commit_delta=after - before,
                    passed=ok_cr_bi,
                    detail="Bidirectional active A + override B, mid-turn revoke B: B 1 pkt, A 0, 0 commits",
                ))
            finally:
                srv_cr.stop()

        # =====================================================================
        # ROUND 4 REGRESSION (Direct path, always-run formal HTTP):
        #   Empty selection (select A -> retain full model ID -> select B ->
        #   delete B -> activeSelection.routeId=="") MUST fail closed with
        #   no_active_route, 0 packets, 0 commits whether model is omitted OR
        #   carries old-window A's full model ID (also covering generate-raw &
        #   summary rollup). Explicit re-select A recovers (1 pkt A, +1 commit).
        # =====================================================================
        with tempfile.TemporaryDirectory(prefix="p1-empty-sel-direct-") as tmp:
            des = Path(tmp)
            srv_es = TavernInstance(binary, des)
            srv_es.start()
            try:
                _, st_set = srv_es.request("GET", "/api/settings")
                cfg_es = dict(st_set["settings"])
                cfg_es["runtimeMode"] = "direct"
                c_mode, _ = srv_es.request("POST", "/api/settings", cfg_es)
                assert c_mode == 200
                _, st_ver = srv_es.request("GET", "/api/settings")
                assert st_ver["settings"].get("runtimeMode") == "direct"

                sess_id = seed_card_and_session(des, extra_turns=6)
                _, st0 = srv_es.request("GET", "/api/routes")
                cv = st0["configVersion"]
                _, ra_resp = srv_es.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "EmptySel Direct A",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "same-model",
                    "apiKey": "sk-p1-fake-es-dir-a",
                })
                ra_id = ra_resp["route"]["routeId"]
                cv = ra_resp["configVersion"]

                _, rb_resp = srv_es.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "EmptySel Direct B",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_b.base_url,
                    "authMode": "required",
                    "defaultModel": "same-model",
                    "apiKey": "sk-p1-fake-es-dir-b",
                })
                rb_id = rb_resp["route"]["routeId"]
                rb_ver = rb_resp["route"]["version"]
                cv = rb_resp["configVersion"]

                # Select A & retain old-window full model ID, then select B, then delete B.
                _, sel_a = srv_es.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": ra_id,
                    "modelId": "same-model",
                })
                cv = sel_a["configVersion"]
                old_a_full_id = f"pt-rt-{ra_id}/same-model"

                _, sel_b = srv_es.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": rb_id,
                    "modelId": "same-model",
                })
                cv = sel_b["configVersion"]

                c_del, del_b = srv_es.request("DELETE", f"/api/routes?routeId={rb_id}&version={rb_ver}")
                assert c_del == 200
                cv = del_b["configVersion"]
                _, st_empty = srv_es.request("GET", "/api/routes")
                sel_is_empty = (
                    st_empty["activeSelection"]["routeId"] == ""
                    and st_empty["activeSelection"]["modelId"] == ""
                )

                # 1) No model override under empty selection -> no_active_route, 0 pkts, 0 commits.
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(des, sess_id)
                sc0, evs0, raw0 = srv_es.chat_stream(sess_id, "Direct empty selection no model")
                after = count_assistant_turns(des, sess_id)
                pa0, pb0 = up_a.snapshot(), up_b.snapshot()
                err0 = extract_sse_error(evs0, raw0)
                ok_es0 = (
                    sel_is_empty
                    and len(pa0) == 0 and len(pb0) == 0
                    and (after - before) == 0
                    and ("no_active_route" in err0 or "model_not_selected" in err0)
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-NoModel",
                    group="G1",
                    run_path="direct/http delete active B -> POST /api/chat/stream (no model)",
                    expected_a=0, actual_a=len(pa0),
                    expected_b=0, actual_b=len(pb0),
                    auth_matched=True,
                    target_error=err0,
                    assistant_commit_delta=after - before,
                    passed=ok_es0,
                    detail="Empty activeSelection with no model -> SSE no_active_route, 0 pkts, 0 commits",
                ))

                # 2) Old-window A full model ID under empty selection (+ generate-raw + follow_active summary rollup)
                #    -> MUST fail closed with no_active_route, 0 pkts, 0 commits, 0 chapters.
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(des, sess_id)
                ch_before_fa = count_chapters(des, sess_id)
                sc1, evs1, raw1 = srv_es.chat_stream(sess_id, "Direct empty selection old window A", model=old_a_full_id)
                after = count_assistant_turns(des, sess_id)
                c_raw, b_raw = srv_es.request("POST", "/api/agent/generate-raw", {
                    "sessionId": sess_id,
                    "model": old_a_full_id,
                    "userInput": "sidecar under empty selection",
                })
                c_roll, b_roll = srv_es.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                ch_after_fa = count_chapters(des, sess_id)
                pa1, pb1 = up_a.snapshot(), up_b.snapshot()
                err1 = extract_sse_error(evs1, raw1)
                raw_err = str(b_raw.get("error", "")) if isinstance(b_raw, dict) else str(b_raw)
                roll_err = str(b_roll.get("error", "")) if isinstance(b_roll, dict) else str(b_roll)
                ok_es1 = (
                    sel_is_empty
                    and st_empty["activeSelection"].get("summaryStatus") == "follow_active"
                    and len(pa1) == 0 and len(pb1) == 0
                    and (after - before) == 0
                    and (ch_after_fa - ch_before_fa) == 0
                    and ("no_active_route" in err1 or "model_not_selected" in err1)
                    and c_raw != 200 and ("no_active_route" in raw_err or "model_not_selected" in raw_err)
                    and c_roll == 400 and ("no_active_route" in roll_err or "model_not_selected" in roll_err)
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-OldWindowID-And-Aux",
                    group="G1",
                    run_path="direct/http empty selection -> chat(pt-rt-A) + generate-raw + rollup(follow_active)",
                    expected_a=0, actual_a=len(pa1),
                    expected_b=0, actual_b=len(pb1),
                    auth_matched=True,
                    target_error=err1 or raw_err or roll_err,
                    assistant_commit_delta=after - before,
                    passed=ok_es1,
                    detail="Empty activeSelection rejects old-window A ID on chat/generate-raw/follow_active rollup: 0 pkts, 0 commits, 0 chapters",
                ))
            finally:
                srv_es.stop()

            # 2b) Restart under empty selection (follow_active) -> rollup still blocked, 0 pkts, 0 chapters -> re-select A recovers.
            srv_es2 = TavernInstance(binary, des)
            srv_es2.start()
            try:
                _, st_fa_rst = srv_es2.request("GET", "/api/routes")
                cv = st_fa_rst["configVersion"]
                fa_rst_empty = (
                    st_fa_rst["activeSelection"].get("routeId") == ""
                    and st_fa_rst["activeSelection"].get("modelId") == ""
                    and st_fa_rst["activeSelection"].get("summaryStatus") == "follow_active"
                )
                up_a.reset("simple")
                up_b.reset("simple")
                ch_before_far = count_chapters(des, sess_id)
                c_far, b_far = srv_es2.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                ch_after_far = count_chapters(des, sess_id)
                pa_far, pb_far = up_a.snapshot(), up_b.snapshot()
                err_far = str(b_far.get("error", "")) if isinstance(b_far, dict) else str(b_far)
                ok_far = (
                    fa_rst_empty
                    and c_far == 400
                    and ("no_active_route" in err_far or "model_not_selected" in err_far)
                    and len(pa_far) == 0 and len(pb_far) == 0
                    and (ch_after_far - ch_before_far) == 0
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-FollowActive-RestartBlocked",
                    group="G1",
                    run_path="direct/http restart -> empty primary (follow_active) -> POST /api/sessions/chapters/rollup",
                    expected_a=0, actual_a=len(pa_far),
                    expected_b=0, actual_b=len(pb_far),
                    auth_matched=fa_rst_empty,
                    target_error=err_far,
                    assistant_commit_delta=ch_after_far - ch_before_far,
                    passed=ok_far,
                    detail="After restart: empty primary still blocks follow_active rollup (0/0 pkts, 0 chapters)",
                ))

                # 3) Explicit operator re-selection of A -> recovers normally (1 pkt A, +1 commit).
                c_re, sel_re = srv_es2.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": ra_id,
                    "modelId": "same-model",
                })
                assert c_re == 200
                up_a.reset("simple")
                up_b.reset("simple")
                before = count_assistant_turns(des, sess_id)
                sc2, evs2, raw2 = srv_es2.chat_stream(sess_id, "Direct after re-selecting A", model=old_a_full_id)
                after = count_assistant_turns(des, sess_id)
                pa2, pb2 = up_a.snapshot(), up_b.snapshot()
                auth_ok2 = len(pa2) == 1 and pa2[0].auth_header == "Bearer sk-p1-fake-es-dir-a"
                ok_es2 = sc2 == 200 and len(pa2) == 1 and len(pb2) == 0 and auth_ok2 and (after - before) == 1
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-ReselectA-Recovers",
                    group="G1",
                    run_path="direct/http POST /api/routes/select(A) -> POST /api/chat/stream",
                    expected_a=1, actual_a=len(pa2),
                    expected_b=0, actual_b=len(pb2),
                    auth_matched=auth_ok2,
                    target_error=extract_sse_error(evs2, raw2),
                    assistant_commit_delta=after - before,
                    passed=ok_es2,
                    detail="After explicit re-select A: 1 pkt to A with A key, 0 to B, +1 commit",
                ))
            finally:
                srv_es2.stop()

        # =====================================================================
        # Round 5: Empty primary selection + explicit independent summary (Direct)
        #   - Normal control: primary B != explicit summary A -> rollup hits A (1/0), +1 chapter.
        #   - Delete B -> activeSelection.routeId == "" while summaryStatus == "explicit" (A) preserved.
        #   - Rollup immediately after delete AND after restart -> 400 no_active_route, 0/0 pkts, 0 chapters.
        #   - Re-select primary A (without modifying summaryMode) -> explicit summary preserved & rollup recovers (+1 chapter, 1/0 pkts).
        # =====================================================================
        with tempfile.TemporaryDirectory(prefix="p1-empty-sel-expsum-direct-") as tmp:
            des_sum = Path(tmp)
            srv_es_sum = TavernInstance(binary, des_sum)
            srv_es_sum.start()
            try:
                _, st_set = srv_es_sum.request("GET", "/api/settings")
                cfg_sum = dict(st_set["settings"])
                cfg_sum["runtimeMode"] = "direct"
                cfg_sum["rollupChunkTurns"] = 4
                cfg_sum["hotWindowTurns"] = 6
                c_mode, _ = srv_es_sum.request("POST", "/api/settings", cfg_sum)
                assert c_mode == 200
                _, st_ver = srv_es_sum.request("GET", "/api/settings")
                assert st_ver["settings"].get("runtimeMode") == "direct"

                sess_id = seed_card_and_session(des_sum, extra_turns=16)
                _, st0 = srv_es_sum.request("GET", "/api/routes")
                cv = st0["configVersion"]
                _, ra_resp = srv_es_sum.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "EmptySel ExpSum Direct A",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_a.base_url,
                    "authMode": "required",
                    "defaultModel": "sum-model-a",
                    "apiKey": "sk-p1-fake-expsum-dir-a",
                })
                ra_id = ra_resp["route"]["routeId"]
                cv = ra_resp["configVersion"]

                _, rb_resp = srv_es_sum.request("POST", "/api/routes", {
                    "configVersion": cv,
                    "displayName": "EmptySel ExpSum Direct B",
                    "kind": "custom",
                    "api": "openai-completions",
                    "baseUrl": up_b.base_url,
                    "authMode": "required",
                    "defaultModel": "main-model-b",
                    "apiKey": "sk-p1-fake-expsum-dir-b",
                })
                rb_id = rb_resp["route"]["routeId"]
                rb_ver = rb_resp["route"]["version"]
                cv = rb_resp["configVersion"]

                # Select B as primary and explicitly configure A as summary route.
                c_sel, sel_b = srv_es_sum.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": rb_id,
                    "modelId": "main-model-b",
                    "summaryMode": "explicit",
                    "summaryRouteId": ra_id,
                    "summaryModelId": "sum-model-a",
                })
                assert c_sel == 200
                cv = sel_b["configVersion"]

                # 1) Normal control: primary B != explicit summary A -> main chat hits B (0/1), rollup hits A (1/0), +1 chapter.
                up_a.reset("simple")
                up_b.reset("simple")
                asst_before_c = count_assistant_turns(des_sum, sess_id)
                sc_chat_c, evs_chat_c, raw_chat_c = srv_es_sum.chat_stream(sess_id, "Direct split-route main chat to B")
                asst_after_c = count_assistant_turns(des_sum, sess_id)
                pa_chat_c, pb_chat_c = up_a.snapshot(), up_b.snapshot()
                ch_before = count_chapters(des_sum, sess_id)
                c_ctrl, b_ctrl = srv_es_sum.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                ch_after = count_chapters(des_sum, sess_id)
                pa_c, pb_c = up_a.snapshot(), up_b.snapshot()
                auth_ok_c = (
                    len(pa_chat_c) == 0 and len(pb_chat_c) == 1
                    and pb_chat_c[0].auth_header == "Bearer sk-p1-fake-expsum-dir-b"
                    and len(pa_c) == 1 and len(pb_c) == 1
                    and pa_c[0].auth_header == "Bearer sk-p1-fake-expsum-dir-a"
                )
                ok_ctrl = (
                    sc_chat_c == 200 and (asst_after_c - asst_before_c) == 1
                    and c_ctrl == 200 and (ch_after - ch_before) == 1
                    and auth_ok_c
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-ExplicitSummary-Control",
                    group="G1",
                    run_path="direct/http primary=B explicit summary=A -> chat(B) + rollup(A)",
                    expected_a=1, actual_a=len(pa_c),
                    expected_b=1, actual_b=len(pb_c),
                    auth_matched=auth_ok_c,
                    target_error=extract_sse_error(evs_chat_c, raw_chat_c) or ("" if c_ctrl == 200 else str(b_ctrl)),
                    assistant_commit_delta=ch_after - ch_before,
                    passed=ok_ctrl,
                    detail="Control (primary B, explicit summary A): main chat -> B (0/1, B key, +1 turn), summary -> A (1/0, A key, +1 chapter)",
                ))

                # 2) Delete B -> activeSelection becomes empty, explicit summary A preserved, rollup blocked.
                c_del, del_b = srv_es_sum.request("DELETE", f"/api/routes?routeId={rb_id}&version={rb_ver}")
                assert c_del == 200
                cv = del_b["configVersion"]
                _, st_empty = srv_es_sum.request("GET", "/api/routes")
                sel_empty = st_empty["activeSelection"]
                preserved_after_del = (
                    sel_empty.get("routeId") == ""
                    and sel_empty.get("modelId") == ""
                    and sel_empty.get("summaryStatus") == "explicit"
                    and sel_empty.get("summaryRouteId") == ra_id
                    and sel_empty.get("summaryModelId") == "sum-model-a"
                )
                up_a.reset("simple")
                up_b.reset("simple")
                ch_before = count_chapters(des_sum, sess_id)
                c_blk, b_blk = srv_es_sum.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                ch_after = count_chapters(des_sum, sess_id)
                pa_blk, pb_blk = up_a.snapshot(), up_b.snapshot()
                err_blk = str(b_blk.get("error", "")) if isinstance(b_blk, dict) else str(b_blk)
                ok_blk = (
                    preserved_after_del
                    and c_blk == 400
                    and ("no_active_route" in err_blk or "model_not_selected" in err_blk)
                    and len(pa_blk) == 0 and len(pb_blk) == 0
                    and (ch_after - ch_before) == 0
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-ExplicitSummary-Blocked",
                    group="G1",
                    run_path="direct/http delete primary B (explicit summary A preserved) -> POST /api/sessions/chapters/rollup",
                    expected_a=0, actual_a=len(pa_blk),
                    expected_b=0, actual_b=len(pb_blk),
                    auth_matched=preserved_after_del,
                    target_error=err_blk,
                    assistant_commit_delta=ch_after - ch_before,
                    passed=ok_blk,
                    detail="Empty primary selection blocks explicit summary rollup: 400 no_active_route, 0/0 pkts, 0 chapters, explicit config preserved",
                ))
            finally:
                srv_es_sum.stop()

            # 3) Restart on same data dir -> still blocked, explicit summary still preserved -> re-select A recovers.
            srv_es_sum2 = TavernInstance(binary, des_sum)
            srv_es_sum2.start()
            try:
                _, st_restart = srv_es_sum2.request("GET", "/api/routes")
                sel_rst = st_restart["activeSelection"]
                cv = st_restart["configVersion"]
                preserved_after_rst = (
                    sel_rst.get("routeId") == ""
                    and sel_rst.get("modelId") == ""
                    and sel_rst.get("summaryStatus") == "explicit"
                    and sel_rst.get("summaryRouteId") == ra_id
                    and sel_rst.get("summaryModelId") == "sum-model-a"
                )
                up_a.reset("simple")
                up_b.reset("simple")
                ch_before = count_chapters(des_sum, sess_id)
                c_rst, b_rst = srv_es_sum2.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                ch_after = count_chapters(des_sum, sess_id)
                pa_rst, pb_rst = up_a.snapshot(), up_b.snapshot()
                err_rst = str(b_rst.get("error", "")) if isinstance(b_rst, dict) else str(b_rst)
                ok_rst = (
                    preserved_after_rst
                    and c_rst == 400
                    and ("no_active_route" in err_rst or "model_not_selected" in err_rst)
                    and len(pa_rst) == 0 and len(pb_rst) == 0
                    and (ch_after - ch_before) == 0
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-ExplicitSummary-RestartBlocked",
                    group="G1",
                    run_path="direct/http restart -> empty primary (explicit summary A preserved) -> POST /api/sessions/chapters/rollup",
                    expected_a=0, actual_a=len(pa_rst),
                    expected_b=0, actual_b=len(pb_rst),
                    auth_matched=preserved_after_rst,
                    target_error=err_rst,
                    assistant_commit_delta=ch_after - ch_before,
                    passed=ok_rst,
                    detail="After restart: empty primary still blocks explicit summary rollup (0/0 pkts, 0 chapters, explicit config preserved)",
                ))

                # 4) Explicitly re-select A as primary (without touching summaryMode) -> explicit summary preserved & recovers.
                c_re, sel_re = srv_es_sum2.request("POST", "/api/routes/select", {
                    "configVersion": cv,
                    "routeId": ra_id,
                    "modelId": "sum-model-a",
                })
                assert c_re == 200
                _, st_rec = srv_es_sum2.request("GET", "/api/routes")
                sel_rec = st_rec["activeSelection"]
                preserved_after_rec = (
                    sel_rec.get("routeId") == ra_id
                    and sel_rec.get("summaryStatus") == "explicit"
                    and sel_rec.get("summaryRouteId") == ra_id
                    and sel_rec.get("summaryModelId") == "sum-model-a"
                )
                up_a.reset("simple")
                up_b.reset("simple")
                ch_before = count_chapters(des_sum, sess_id)
                c_rec, b_rec = srv_es_sum2.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                ch_after = count_chapters(des_sum, sess_id)
                pa_rec, pb_rec = up_a.snapshot(), up_b.snapshot()
                auth_ok_rec = len(pa_rec) == 1 and pa_rec[0].auth_header == "Bearer sk-p1-fake-expsum-dir-a"
                ok_rec = (
                    preserved_after_rec
                    and c_rec == 200
                    and len(pa_rec) == 1 and len(pb_rec) == 0
                    and auth_ok_rec
                    and (ch_after - ch_before) == 1
                )
                reports.append(CaseReport(
                    case_id="G1-EmptySelection-Direct-ExplicitSummary-ReselectRecovers",
                    group="G1",
                    run_path="direct/http POST /api/routes/select(A) -> POST /api/sessions/chapters/rollup",
                    expected_a=1, actual_a=len(pa_rec),
                    expected_b=0, actual_b=len(pb_rec),
                    auth_matched=auth_ok_rec and preserved_after_rec,
                    target_error="" if c_rec == 200 else str(b_rec),
                    assistant_commit_delta=ch_after - ch_before,
                    passed=ok_rec,
                    detail="After explicit primary re-select A: explicit summary preserved & rollup recovers (1/0 pkts, +1 chapter)",
                ))
            finally:
                srv_es_sum2.stop()

        # Mid-turn empty primary selection during cross-route tool continuation (Direct, 4 cases):
        # 1. Delete primary B mid-turn while old window targets A -> 1 pkt at delete, 0 tool continuation, no_active_route, +0 commit.
        # 2. Control: no delete -> 2 pkts (pkt 2 has tool result), +1 commit.
        # 3. Control: B primary, delete target A mid-turn -> 1 pkt at delete, 0 tool continuation, route_not_found, +0 commit.
        # 4. Control: A primary, call A, delete unrelated B mid-turn -> 1 pkt at delete, 2 pkts total (pkt 2 has tool result), +1 commit.
        for mt_case_suffix, mt_mode in [
            ("DeletePrimaryBBlocksA", "delete_primary_b"),
            ("ControlNoDelete", "no_delete"),
            ("ControlDeleteTargetA", "delete_target_a"),
            ("ControlDeleteUnrelatedB", "delete_unrelated_b"),
        ]:
            with tempfile.TemporaryDirectory(prefix=f"p1-midturn-direct-{mt_mode}-") as tmp:
                dmt = Path(tmp)
                create_legacy_db(dmt, {
                    "runtimeMode": "direct",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-mt-direct-a",
                    "defaultModel": "same-model",
                    "modelsSource": "",
                })
                srv_mt = TavernInstance(binary, dmt)
                srv_mt.start()
                try:
                    c_sg, cur_s = srv_mt.request("GET", "/api/settings")
                    assert c_sg == 200 and isinstance(cur_s, dict) and isinstance(cur_s.get("settings"), dict)
                    cfg_mt = dict(cur_s["settings"])
                    cfg_mt["runtimeMode"] = "direct"
                    c_sp, _ = srv_mt.request("POST", "/api/settings", cfg_mt)
                    assert c_sp == 200
                    _, chk_s = srv_mt.request("GET", "/api/settings")
                    assert chk_s["settings"].get("runtimeMode") == "direct", (
                        f"expected direct, got {chk_s['settings'].get('runtimeMode')!r}"
                    )

                    sess_id = seed_card_and_session(dmt)
                    _, rs0 = srv_mt.request("GET", "/api/routes")
                    ra_id = rs0["routes"][0]["routeId"]
                    ra_ver = rs0["routes"][0]["version"]
                    cv = rs0["configVersion"]
                    c_rb, rb_resp = srv_mt.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "MidTurnDirect B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "same-model",
                        "apiKey": "sk-p1-fake-mt-direct-b",
                    })
                    assert c_rb in (200, 201)
                    rb_id = rb_resp["route"]["routeId"]
                    rb_ver = rb_resp["route"]["version"]
                    cv = rb_resp["configVersion"]

                    # Select A first (retaining old window's full model ID for A), then switch to B unless unrelated-B control.
                    c_sa, sa_resp = srv_mt.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": ra_id,
                        "modelId": "same-model",
                    })
                    assert c_sa == 200
                    cv = sa_resp["configVersion"]
                    old_window_model_a = f"pt-rt-{ra_id}/same-model"
                    if mt_mode != "delete_unrelated_b":
                        c_sb, sb_resp = srv_mt.request("POST", "/api/routes/select", {
                            "configVersion": cv,
                            "routeId": rb_id,
                            "modelId": "same-model",
                        })
                        assert c_sb == 200
                        cv = sb_resp["configVersion"]

                    hook_info: dict[str, Any] = {
                        "del_code": None,
                        "active_after_del": None,
                        "pkts_at_delete": 0,
                    }

                    def _mt_direct_hook() -> None:
                        if mt_mode == "no_delete":
                            hook_info["pkts_at_delete"] = len(up_a.snapshot())
                            return
                        target_del_id = rb_id if mt_mode in ("delete_primary_b", "delete_unrelated_b") else ra_id
                        target_del_ver = rb_ver if mt_mode in ("delete_primary_b", "delete_unrelated_b") else ra_ver
                        dc, _ = srv_mt.request("DELETE", f"/api/routes?routeId={urllib.parse.quote(target_del_id)}&version={target_del_ver}")
                        hook_info["del_code"] = dc
                        _, rs_after = srv_mt.request("GET", "/api/routes")
                        hook_info["active_after_del"] = rs_after.get("activeSelection", {}).get("routeId", "")
                        hook_info["pkts_at_delete"] = len(up_a.snapshot())

                    up_a.reset("recall_then_reply", hook=_mt_direct_hook)
                    up_b.reset("simple")
                    before = count_assistant_turns(dmt, sess_id)
                    sc, evs, raw = srv_mt.chat_stream(
                        sess_id,
                        f"Mid-turn empty primary direct test ({mt_mode})",
                        model=old_window_model_a,
                    )
                    after = count_assistant_turns(dmt, sess_id)
                    pa, pb = up_a.snapshot(), up_b.snapshot()
                    err_msg = extract_sse_error(evs, raw)
                    tool_cont_pkts = sum(1 for p in pa if p.has_tool_result)
                    auth_ok = len(pa) >= 1 and all(p.auth_header == "Bearer sk-p1-fake-mt-direct-a" for p in pa)

                    if mt_mode == "delete_primary_b":
                        ok_mt = (
                            hook_info["del_code"] == 200
                            and hook_info["active_after_del"] == ""
                            and hook_info["pkts_at_delete"] == 1
                            and len(pa) == 1 and len(pb) == 0
                            and tool_cont_pkts == 0
                            and auth_ok
                            and (after - before) == 0
                            and ("no_active_route" in err_msg or "model_not_selected" in err_msg)
                        )
                        exp_a = 1
                    elif mt_mode == "delete_target_a":
                        ok_mt = (
                            hook_info["del_code"] == 200
                            and hook_info["active_after_del"] == rb_id
                            and hook_info["pkts_at_delete"] == 1
                            and len(pa) == 1 and len(pb) == 0
                            and tool_cont_pkts == 0
                            and auth_ok
                            and (after - before) == 0
                            and ("route_not_found" in err_msg)
                        )
                        exp_a = 1
                    elif mt_mode == "delete_unrelated_b":
                        ok_mt = (
                            sc == 200
                            and hook_info["del_code"] == 200
                            and hook_info["active_after_del"] == ra_id
                            and hook_info["pkts_at_delete"] == 1
                            and len(pa) == 2 and len(pb) == 0
                            and tool_cont_pkts == 1
                            and auth_ok
                            and (after - before) == 1
                            and err_msg == ""
                        )
                        exp_a = 2
                    else:  # no_delete
                        ok_mt = (
                            sc == 200
                            and hook_info["pkts_at_delete"] == 1
                            and len(pa) == 2 and len(pb) == 0
                            and tool_cont_pkts == 1
                            and auth_ok
                            and (after - before) == 1
                            and err_msg == ""
                        )
                        exp_a = 2

                    reports.append(CaseReport(
                        case_id=f"G1-MidTurnEmptyPrimary-Direct-{mt_case_suffix}",
                        group="G1",
                        run_path=f"direct/http POST /api/chat/stream(model=A) + mid-turn({mt_mode})",
                        expected_a=exp_a, actual_a=len(pa),
                        expected_b=0, actual_b=len(pb),
                        auth_matched=auth_ok,
                        target_error=err_msg,
                        assistant_commit_delta=after - before,
                        passed=ok_mt,
                        detail=(
                            f"Direct mid-turn {mt_mode}: at_delete_pkts={hook_info['pkts_at_delete']}, "
                            f"tool_continuation_pkts={tool_cont_pkts}, active_after_del={hook_info['active_after_del']!r}, "
                            f"err={err_msg!r}, commit_delta={after - before}"
                        ),
                    ))
                finally:
                    srv_mt.stop()

        # Manual pi/auth.json (re-indent & unrelated record) -> rotate A -> fail-closed before send & after restart.
        for variant_id, edit_kind in [
            ("G4-ManualAuth-Reindent-Rotate-FailClosed", "reindent"),
            ("G4-ManualAuth-UnrelatedRecord-Rotate-FailClosed", "unrelated"),
        ]:
            with tempfile.TemporaryDirectory(prefix=f"p1-manauth-{edit_kind}-") as tmp:
                dma = Path(tmp)
                create_legacy_db(dma, {
                    "runtimeMode": "pi_rpc",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-ma-a-v1",
                    "defaultModel": "same-model",
                    "modelsSource": "",
                })
                srv_ma1 = TavernInstance(binary, dma, runtime_dir=runtime_dir)
                srv_ma1.start()
                try:
                    sess_id = seed_card_and_session(dma)
                    _, rs0 = srv_ma1.request("GET", "/api/routes")
                    ra_id = rs0["routes"][0]["routeId"]
                    ra_ver = rs0["routes"][0]["version"]
                    cv = rs0["configVersion"]
                    _, rb_resp = srv_ma1.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "ManualAuth B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "same-model",
                        "apiKey": "sk-p1-fake-ma-b-v1",
                    })
                    cv = rb_resp["configVersion"]
                    srv_ma1.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": ra_id,
                        "modelId": "same-model",
                    })
                finally:
                    srv_ma1.stop()

                auth_file = dma / "pi" / "auth.json"
                orig_auth_obj = json.loads(auth_file.read_text(encoding="utf-8"))
                if edit_kind == "reindent":
                    edited_bytes = (json.dumps(orig_auth_obj, indent=2) + "\n").encode("utf-8")
                else:
                    orig_auth_obj["unrelated-synth-prov"] = {"type": "api_key", "key": "sk-p1-fake-unrelated"}
                    edited_bytes = (json.dumps(orig_auth_obj) + "\n").encode("utf-8")
                auth_file.write_bytes(edited_bytes)
                before_sha = sha256_bytes(edited_bytes)

                # Restart -> manual -> rotate A -> chat (no override) -> must fail-closed with 0 pkts.
                srv_ma2 = TavernInstance(binary, dma, runtime_dir=runtime_dir)
                srv_ma2.start()
                try:
                    _, rs1 = srv_ma2.request("GET", "/api/routes")
                    manual_before_rot = rs1.get("piModelsConfig") == "manual"
                    ra_row = next(r for r in rs1["routes"] if r["routeId"] == ra_id)
                    rot_code, rot_body = srv_ma2.request("POST", "/api/routes/credentials", {
                        "routeId": ra_id,
                        "version": ra_row["version"],
                        "action": "set",
                        "apiKey": "sk-p1-fake-ma-a-v2",
                    })
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before1 = count_assistant_turns(dma, sess_id)
                    _, evs1, raw1 = srv_ma2.chat_stream(sess_id, "Manual auth rotated A before restart")
                    after1 = count_assistant_turns(dma, sess_id)
                    pa1, pb1 = up_a.snapshot(), up_b.snapshot()
                    err1 = extract_sse_error(evs1, raw1)
                    sha_after1 = sha256_bytes(auth_file.read_bytes())
                finally:
                    srv_ma2.stop()

                # Second restart -> chat (no override) -> must STILL fail-closed with 0 pkts.
                srv_ma3 = TavernInstance(binary, dma, runtime_dir=runtime_dir)
                srv_ma3.start()
                try:
                    _, rs2 = srv_ma3.request("GET", "/api/routes")
                    manual_after_restart = rs2.get("piModelsConfig") == "manual"
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before2 = count_assistant_turns(dma, sess_id)
                    _, evs2, raw2 = srv_ma3.chat_stream(sess_id, "Manual auth rotated A after restart")
                    after2 = count_assistant_turns(dma, sess_id)
                    pa2, pb2 = up_a.snapshot(), up_b.snapshot()
                    err2 = extract_sse_error(evs2, raw2)
                    sha_after2 = sha256_bytes(auth_file.read_bytes())
                finally:
                    srv_ma3.stop()

                ok_ma = (
                    manual_before_rot
                    and manual_after_restart
                    and rot_code == 200
                    and rot_body.get("credentialStatus") == "configured"
                    and rot_body.get("piModelsConfig") == "manual"
                    and rot_body.get("piModelsUpdated") is False
                    and "尚未生效" in str(rot_body.get("piModelsNotice", ""))
                    and len(pa1) == 0 and len(pb1) == 0 and (after1 - before1) == 0
                    and "manual_pi_config_out_of_sync" in err1
                    and len(pa2) == 0 and len(pb2) == 0 and (after2 - before2) == 0
                    and "manual_pi_config_out_of_sync" in err2
                    and before_sha == sha_after1 == sha_after2
                )
                reports.append(CaseReport(
                    case_id=variant_id,
                    group="G4",
                    run_path=f"pi_rpc/http manual auth.json ({edit_kind}) + rotate A + restart",
                    expected_a=0, actual_a=len(pa1) + len(pa2),
                    expected_b=0, actual_b=len(pb1) + len(pb2),
                    auth_matched=(len(pa1) + len(pa2) == 0),
                    target_error=err1 or err2,
                    assistant_commit_delta=(after1 - before1) + (after2 - before2),
                    passed=ok_ma,
                    detail=f"Manual auth.json ({edit_kind}) preserved byte-for-byte; rotate reports manual/not-effective; 0 old-key pkts & 0 commits before and after restart",
                ))

        # =====================================================================
        # BUNDLED PI RUNTIME CASES (executed when --runtime <dir> is provided):
        #   - Dual same-model routes selectable via GET /api/pi/models (auth.json "key")
        #   - Managed Pi mid-turn revoke before tool continuation (0 continuation, 0 commit)
        #   - Cross-route old-window override (active B + override A -> mid-turn revoke A,
        #     bidirectional active A + override B -> mid-turn revoke B, controls)
        #   - Unedited managed auth.json rotation control (uses new key v2, 0 old key, across restart)
        #   - Manual models.json Pi mid-turn revoke before tool continuation (0 continuation, 0 commit, manual untouched)
        # =====================================================================
        if runtime_dir:
            with tempfile.TemporaryDirectory(prefix="p1-pi-managed-") as tmp:
                dpi = Path(tmp)
                srv_pi = TavernInstance(binary, dpi, runtime_dir=runtime_dir)
                srv_pi.start()
                try:
                    sess_id = seed_card_and_session(dpi)
                    _, rstate = srv_pi.request("GET", "/api/routes")
                    cv = rstate["configVersion"]
                    c_a, b_a = srv_pi.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "Pi Managed A",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_a.base_url,
                        "authMode": "required",
                        "defaultModel": "shared-pi-model",
                        "apiKey": "sk-p1-fake-pi-a",
                    })
                    assert c_a == 200
                    pi_route_a = b_a["route"]["routeId"]
                    pi_ver_a = b_a["route"]["version"]
                    cv = b_a["configVersion"]
                    c_b, b_b = srv_pi.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "Pi Managed B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "shared-pi-model",
                        "apiKey": "sk-p1-fake-pi-b",
                    })
                    assert c_b == 200
                    pi_route_b = b_b["route"]["routeId"]
                    cv = b_b["configVersion"]
                    c_sel, _ = srv_pi.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": pi_route_a,
                        "modelId": "shared-pi-model",
                    })
                    assert c_sel == 200

                    # Verify GET /api/pi/models lists BOTH managed same-model routes with exact
                    # (routeId, provider, modelId, composite id) bindings and flat models list.
                    c_m, b_m = srv_pi.request("GET", "/api/pi/models")
                    has_both, val_reason = validate_dual_pi_models_response(
                        b_m if c_m == 200 else None,
                        pi_route_a,
                        pi_route_b,
                        "shared-pi-model",
                    )
                    pi_models_cnt = len(b_m.get("piModels", [])) if isinstance(b_m, dict) and isinstance(b_m.get("piModels"), list) else 0
                    reports.append(CaseReport(
                        case_id="G1-Pi-DualSameModel-ModelsAPI",
                        group="G1",
                        run_path="pi_rpc/http GET /api/pi/models (2 same-model routes)",
                        expected_a=0, actual_a=0,
                        expected_b=0, actual_b=0,
                        auth_matched=True,
                        target_error="" if has_both else f"http={c_m}:{val_reason}",
                        assistant_commit_delta=0,
                        passed=has_both,
                        detail=f"GET /api/pi/models verified {pi_models_cnt} piModels with exact (routeId, provider, modelId, id) bindings for both routes",
                    ))

                    # Managed Pi mid-turn revoke before tool continuation
                    pi_revoke_res: dict[str, Any] = {}

                    def pi_revoke_hook() -> None:
                        rc, rb = srv_pi.request("POST", "/api/routes/credentials", {
                            "routeId": pi_route_a,
                            "version": pi_ver_a,
                            "action": "revoke",
                        })
                        pi_revoke_res["code"] = rc
                        pi_revoke_res["body"] = rb

                    up_a.reset("recall_then_reply", hook=pi_revoke_hook)
                    up_b.reset("simple")
                    before = count_assistant_turns(dpi, sess_id)
                    sc, evs, raw = srv_pi.chat_stream(sess_id, "Bundled Pi managed mid-turn revoke test")
                    after = count_assistant_turns(dpi, sess_id)
                    pa, pb = up_a.snapshot(), up_b.snapshot()
                    err_msg = extract_sse_error(evs, raw)
                    auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-pi-a"
                    ok_pi_rev = (
                        pi_revoke_res.get("code") == 200
                        and len(pa) == 1 and len(pb) == 0
                        and auth_ok
                        and (after - before) == 0
                        and err_msg != ""
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-Managed-MidTurn-Revoke-Before-Continuation",
                        group="G1",
                        run_path="pi_rpc/http POST /api/chat/stream + credentials(revoke)",
                        expected_a=1, actual_a=len(pa),
                        expected_b=0, actual_b=len(pb),
                        auth_matched=auth_ok,
                        target_error=err_msg,
                        assistant_commit_delta=after - before,
                        passed=ok_pi_rev,
                        detail="Bundled Pi managed mid-turn revoke: 1 pkt, 0 continuation, 0 commit",
                    ))
                finally:
                    srv_pi.stop()

            # Bundled Pi: Cross-route old-window model override + bidirectional + controls
            with tempfile.TemporaryDirectory(prefix="p1-pi-crossroute-") as tmp:
                dpcr = Path(tmp)
                create_legacy_db(dpcr, {
                    "runtimeMode": "pi_rpc",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-picr-a-v1",
                    "defaultModel": "same-model",
                    "modelsSource": "",
                })
                srv_pcr = TavernInstance(binary, dpcr, runtime_dir=runtime_dir)
                srv_pcr.start()
                try:
                    sess_id = seed_card_and_session(dpcr)
                    _, rs0 = srv_pcr.request("GET", "/api/routes")
                    ra_id = rs0["routes"][0]["routeId"]
                    ra_ver = rs0["routes"][0]["version"]
                    cv = rs0["configVersion"]
                    _, rb_resp = srv_pcr.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "PiCross B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "same-model",
                        "apiKey": "sk-p1-fake-picr-b-v1",
                    })
                    rb_id = rb_resp["route"]["routeId"]
                    rb_ver = rb_resp["route"]["version"]
                    cv = rb_resp["configVersion"]

                    # Fetch A & B full model IDs from /api/pi/models.
                    mc, mbody = srv_pcr.request("GET", "/api/pi/models")
                    a_full_id = f"pt-rt-{ra_id}/same-model"
                    b_full_id = f"pt-rt-{rb_id}/same-model"
                    models_valid = mc == 200 and a_full_id in mbody.get("models", []) and b_full_id in mbody.get("models", [])

                    # Switch global selection to B, send old-window override A, mid-turn revoke A.
                    _, sel_b = srv_pcr.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": rb_id,
                        "modelId": "same-model",
                    })
                    cv = sel_b["configVersion"]

                    pcr_rev_a: dict[str, Any] = {}

                    def pcr_revoke_a_hook() -> None:
                        rc, rb = srv_pcr.request("POST", "/api/routes/credentials", {
                            "routeId": ra_id,
                            "version": ra_ver,
                            "action": "revoke",
                        })
                        pcr_rev_a["code"] = rc
                        pcr_rev_a["body"] = rb

                    up_a.reset("recall_then_reply", hook=pcr_revoke_a_hook)
                    up_b.reset("simple")
                    before = count_assistant_turns(dpcr, sess_id)
                    sc, evs, raw = srv_pcr.chat_stream(sess_id, "Bundled Pi active B + override A revoke A", model=a_full_id)
                    after = count_assistant_turns(dpcr, sess_id)
                    pa, pb = up_a.snapshot(), up_b.snapshot()
                    err_msg = extract_sse_error(evs, raw)
                    auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-picr-a-v1"
                    ok_pcr1 = (
                        models_valid
                        and pcr_rev_a.get("code") == 200
                        and pcr_rev_a.get("body", {}).get("credentialStatus") == "revoked"
                        and len(pa) == 1 and len(pb) == 0
                        and auth_ok
                        and (after - before) == 0
                        and err_msg != ""
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-CrossRoute-ActiveB-OverrideA-RevokeA",
                        group="G1",
                        run_path="pi_rpc/http active=B override=pt-rt-A + credentials(revoke A)",
                        expected_a=1, actual_a=len(pa),
                        expected_b=0, actual_b=len(pb),
                        auth_matched=auth_ok,
                        target_error=err_msg,
                        assistant_commit_delta=after - before,
                        passed=ok_pcr1,
                        detail="Bundled Pi active B + old-window override A, mid-turn revoke A: A 1 pkt, B 0, 0 commits",
                    ))

                    # Control: active B + override B while A is revoked -> B 2 pkts, 1 commit.
                    up_a.reset("simple")
                    up_b.reset("recall_then_reply")
                    before = count_assistant_turns(dpcr, sess_id)
                    sc, evs, raw = srv_pcr.chat_stream(sess_id, "Bundled Pi control active B + override B", model=b_full_id)
                    after = count_assistant_turns(dpcr, sess_id)
                    pa, pb = up_a.snapshot(), up_b.snapshot()
                    auth_ok = len(pb) == 2 and all(p.auth_header == "Bearer sk-p1-fake-picr-b-v1" for p in pb)
                    ok_pcr_ctrl = sc == 200 and len(pa) == 0 and len(pb) == 2 and auth_ok and (after - before) == 1
                    reports.append(CaseReport(
                        case_id="G1-Pi-CrossRoute-Control-ActiveB-OverrideB",
                        group="G1",
                        run_path="pi_rpc/http active=B override=pt-rt-B (A revoked)",
                        expected_a=0, actual_a=len(pa),
                        expected_b=2, actual_b=len(pb),
                        auth_matched=auth_ok,
                        target_error=extract_sse_error(evs, raw),
                        assistant_commit_delta=after - before,
                        passed=ok_pcr_ctrl,
                        detail="Bundled Pi control active B + override B while A revoked: B 2 pkts, 1 commit",
                    ))

                    # Bidirectional: re-authorize A (v2), switch global selection to A, send override B, mid-turn revoke B.
                    _, rs_mid = srv_pcr.request("GET", "/api/routes")
                    ra_ver = next(r["version"] for r in rs_mid["routes"] if r["routeId"] == ra_id)
                    rb_ver = next(r["version"] for r in rs_mid["routes"] if r["routeId"] == rb_id)
                    _, set_a = srv_pcr.request("POST", "/api/routes/credentials", {
                        "routeId": ra_id,
                        "version": ra_ver,
                        "action": "set",
                        "apiKey": "sk-p1-fake-picr-a-v2",
                    })
                    cv = set_a["configVersion"]
                    _, sel_a = srv_pcr.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": ra_id,
                        "modelId": "same-model",
                    })
                    cv = sel_a["configVersion"]

                    pcr_rev_b: dict[str, Any] = {}

                    def pcr_revoke_b_hook() -> None:
                        rc, rb = srv_pcr.request("POST", "/api/routes/credentials", {
                            "routeId": rb_id,
                            "version": rb_ver,
                            "action": "revoke",
                        })
                        pcr_rev_b["code"] = rc
                        pcr_rev_b["body"] = rb

                    up_a.reset("simple")
                    up_b.reset("recall_then_reply", hook=pcr_revoke_b_hook)
                    before = count_assistant_turns(dpcr, sess_id)
                    sc, evs, raw = srv_pcr.chat_stream(sess_id, "Bundled Pi active A + override B revoke B", model=b_full_id)
                    after = count_assistant_turns(dpcr, sess_id)
                    pa, pb = up_a.snapshot(), up_b.snapshot()
                    err_msg = extract_sse_error(evs, raw)
                    auth_ok = len(pb) == 1 and pb[0].auth_header == "Bearer sk-p1-fake-picr-b-v1"
                    ok_pcr_bi = (
                        pcr_rev_b.get("code") == 200
                        and pcr_rev_b.get("body", {}).get("credentialStatus") == "revoked"
                        and len(pa) == 0 and len(pb) == 1
                        and auth_ok
                        and (after - before) == 0
                        and err_msg != ""
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-CrossRoute-Bidirectional-ActiveA-OverrideB-RevokeB",
                        group="G1",
                        run_path="pi_rpc/http active=A override=pt-rt-B + credentials(revoke B)",
                        expected_a=0, actual_a=len(pa),
                        expected_b=1, actual_b=len(pb),
                        auth_matched=auth_ok,
                        target_error=err_msg,
                        assistant_commit_delta=after - before,
                        passed=ok_pcr_bi,
                        detail="Bundled Pi bidirectional active A + override B, mid-turn revoke B: B 1 pkt, A 0, 0 commits",
                    ))
                finally:
                    srv_pcr.stop()

            # Bundled Pi: Round 4 empty-selection regression (select A -> retain full model ID ->
            # select B -> delete B -> activeSelection.routeId=="" -> no model & old-window A ID
            # & generate-raw & rollup ALL fail closed -> explicit re-select A recovers).
            with tempfile.TemporaryDirectory(prefix="p1-pi-empty-sel-") as tmp:
                dpes = Path(tmp)
                create_legacy_db(dpes, {
                    "runtimeMode": "pi_rpc",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-es-pi-a",
                    "defaultModel": "same-model",
                    "modelsSource": "",
                })
                srv_pes = TavernInstance(binary, dpes, runtime_dir=runtime_dir)
                srv_pes.start()
                try:
                    _, st_ver = srv_pes.request("GET", "/api/settings")
                    assert st_ver["settings"].get("runtimeMode") == "pi_rpc"

                    sess_id = seed_card_and_session(dpes, extra_turns=6)
                    _, rs0 = srv_pes.request("GET", "/api/routes")
                    ra_id = rs0["routes"][0]["routeId"]
                    cv = rs0["configVersion"]
                    _, rb_resp = srv_pes.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "EmptySel Pi B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "same-model",
                        "apiKey": "sk-p1-fake-es-pi-b",
                    })
                    rb_id = rb_resp["route"]["routeId"]
                    rb_ver = rb_resp["route"]["version"]
                    cv = rb_resp["configVersion"]

                    # Retain A's full model ID from /api/pi/models while A is selected.
                    mc, mbody = srv_pes.request("GET", "/api/pi/models")
                    old_a_full_id = f"pt-rt-{ra_id}/same-model"
                    has_a_model = mc == 200 and old_a_full_id in mbody.get("models", [])

                    # Switch to B, then delete B -> activeSelection becomes empty.
                    _, sel_b = srv_pes.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": rb_id,
                        "modelId": "same-model",
                    })
                    cv = sel_b["configVersion"]
                    c_del, del_b = srv_pes.request("DELETE", f"/api/routes?routeId={rb_id}&version={rb_ver}")
                    assert c_del == 200
                    cv = del_b["configVersion"]
                    _, st_empty = srv_pes.request("GET", "/api/routes")
                    sel_is_empty = (
                        st_empty["activeSelection"]["routeId"] == ""
                        and st_empty["activeSelection"]["modelId"] == ""
                    )

                    # 1) No model override under empty selection -> no_active_route, 0 pkts, 0 commits.
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before = count_assistant_turns(dpes, sess_id)
                    sc0, evs0, raw0 = srv_pes.chat_stream(sess_id, "Bundled Pi empty selection no model")
                    after = count_assistant_turns(dpes, sess_id)
                    pa0, pb0 = up_a.snapshot(), up_b.snapshot()
                    err0 = extract_sse_error(evs0, raw0)
                    ok_pes0 = (
                        has_a_model and sel_is_empty
                        and len(pa0) == 0 and len(pb0) == 0
                        and (after - before) == 0
                        and ("no_active_route" in err0 or "model_not_selected" in err0)
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-NoModel",
                        group="G1",
                        run_path="pi_rpc/http delete active B -> POST /api/chat/stream (no model)",
                        expected_a=0, actual_a=len(pa0),
                        expected_b=0, actual_b=len(pb0),
                        auth_matched=True,
                        target_error=err0,
                        assistant_commit_delta=after - before,
                        passed=ok_pes0,
                        detail="Bundled Pi empty activeSelection with no model -> SSE no_active_route, 0 pkts, 0 commits",
                    ))

                    # 2) Old-window A full model ID under empty selection (+ generate-raw + summary rollup)
                    #    -> MUST fail closed with no_active_route, 0 pkts, 0 commits.
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before = count_assistant_turns(dpes, sess_id)
                    sc1, evs1, raw1 = srv_pes.chat_stream(sess_id, "Bundled Pi empty selection old window A", model=old_a_full_id)
                    after = count_assistant_turns(dpes, sess_id)
                    c_raw, b_raw = srv_pes.request("POST", "/api/agent/generate-raw", {
                        "sessionId": sess_id,
                        "model": old_a_full_id,
                        "userInput": "sidecar under empty selection",
                    })
                    c_roll, b_roll = srv_pes.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                    pa1, pb1 = up_a.snapshot(), up_b.snapshot()
                    err1 = extract_sse_error(evs1, raw1)
                    raw_err = str(b_raw.get("error", "")) if isinstance(b_raw, dict) else str(b_raw)
                    roll_err = str(b_roll.get("error", "")) if isinstance(b_roll, dict) else str(b_roll)
                    ok_pes1 = (
                        sel_is_empty
                        and st_empty["activeSelection"].get("summaryStatus") == "follow_active"
                        and len(pa1) == 0 and len(pb1) == 0
                        and (after - before) == 0
                        and (count_chapters(dpes, sess_id) == 0)
                        and ("no_active_route" in err1 or "model_not_selected" in err1)
                        and c_raw != 200 and ("no_active_route" in raw_err or "model_not_selected" in raw_err)
                        and c_roll == 400 and ("no_active_route" in roll_err or "model_not_selected" in roll_err)
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-OldWindowID-And-Aux",
                        group="G1",
                        run_path="pi_rpc/http empty selection -> chat(pt-rt-A) + generate-raw + rollup(follow_active)",
                        expected_a=0, actual_a=len(pa1),
                        expected_b=0, actual_b=len(pb1),
                        auth_matched=True,
                        target_error=err1 or raw_err or roll_err,
                        assistant_commit_delta=after - before,
                        passed=ok_pes1,
                        detail="Bundled Pi empty activeSelection rejects old-window A ID on chat/generate-raw/follow_active rollup: 0 pkts, 0 commits, 0 chapters",
                    ))
                finally:
                    srv_pes.stop()

                # 2b) Restart under empty selection (follow_active) -> rollup still blocked, 0 pkts, 0 chapters -> re-select A recovers.
                srv_pes2 = TavernInstance(binary, dpes, runtime_dir=runtime_dir)
                srv_pes2.start()
                try:
                    _, st_fa_rst = srv_pes2.request("GET", "/api/routes")
                    cv = st_fa_rst["configVersion"]
                    fa_rst_empty = (
                        st_fa_rst["activeSelection"].get("routeId") == ""
                        and st_fa_rst["activeSelection"].get("modelId") == ""
                        and st_fa_rst["activeSelection"].get("summaryStatus") == "follow_active"
                    )
                    up_a.reset("simple")
                    up_b.reset("simple")
                    ch_before_far = count_chapters(dpes, sess_id)
                    c_far, b_far = srv_pes2.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                    ch_after_far = count_chapters(dpes, sess_id)
                    pa_far, pb_far = up_a.snapshot(), up_b.snapshot()
                    err_far = str(b_far.get("error", "")) if isinstance(b_far, dict) else str(b_far)
                    ok_far = (
                        fa_rst_empty
                        and c_far == 400
                        and ("no_active_route" in err_far or "model_not_selected" in err_far)
                        and len(pa_far) == 0 and len(pb_far) == 0
                        and (ch_after_far - ch_before_far) == 0
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-FollowActive-RestartBlocked",
                        group="G1",
                        run_path="pi_rpc/http restart -> empty primary (follow_active) -> POST /api/sessions/chapters/rollup",
                        expected_a=0, actual_a=len(pa_far),
                        expected_b=0, actual_b=len(pb_far),
                        auth_matched=fa_rst_empty,
                        target_error=err_far,
                        assistant_commit_delta=ch_after_far - ch_before_far,
                        passed=ok_far,
                        detail="Bundled Pi after restart: empty primary still blocks follow_active rollup (0/0 pkts, 0 chapters)",
                    ))

                    # 3) Explicit operator re-selection of A -> recovers normally (1 pkt A, +1 commit).
                    c_re, _ = srv_pes2.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": ra_id,
                        "modelId": "same-model",
                    })
                    assert c_re == 200
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before = count_assistant_turns(dpes, sess_id)
                    sc2, evs2, raw2 = srv_pes2.chat_stream(sess_id, "Bundled Pi after re-selecting A", model=old_a_full_id)
                    after = count_assistant_turns(dpes, sess_id)
                    pa2, pb2 = up_a.snapshot(), up_b.snapshot()
                    auth_ok2 = len(pa2) == 1 and pa2[0].auth_header == "Bearer sk-p1-fake-es-pi-a"
                    ok_pes2 = sc2 == 200 and len(pa2) == 1 and len(pb2) == 0 and auth_ok2 and (after - before) == 1
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-ReselectA-Recovers",
                        group="G1",
                        run_path="pi_rpc/http POST /api/routes/select(A) -> POST /api/chat/stream",
                        expected_a=1, actual_a=len(pa2),
                        expected_b=0, actual_b=len(pb2),
                        auth_matched=auth_ok2,
                        target_error=extract_sse_error(evs2, raw2),
                        assistant_commit_delta=after - before,
                        passed=ok_pes2,
                        detail="Bundled Pi after explicit re-select A: 1 pkt to A with A key, 0 to B, +1 commit",
                    ))
                finally:
                    srv_pes2.stop()

            # Bundled Pi: Round 5 empty primary selection + explicit independent summary regression
            with tempfile.TemporaryDirectory(prefix="p1-pi-empty-sel-expsum-") as tmp:
                dpes_sum = Path(tmp)
                create_legacy_db(dpes_sum, {
                    "runtimeMode": "pi_rpc",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-expsum-pi-a",
                    "defaultModel": "sum-model-a",
                    "modelsSource": "",
                    "rollupChunkTurns": 4,
                    "hotWindowTurns": 6,
                })
                srv_pes_sum = TavernInstance(binary, dpes_sum, runtime_dir=runtime_dir)
                srv_pes_sum.start()
                try:
                    _, st_ver = srv_pes_sum.request("GET", "/api/settings")
                    assert st_ver["settings"].get("runtimeMode") == "pi_rpc"

                    sess_id = seed_card_and_session(dpes_sum, extra_turns=16)
                    _, rs0 = srv_pes_sum.request("GET", "/api/routes")
                    ra_id = rs0["routes"][0]["routeId"]
                    cv = rs0["configVersion"]
                    _, rb_resp = srv_pes_sum.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "EmptySel ExpSum Pi B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "main-model-b",
                        "apiKey": "sk-p1-fake-expsum-pi-b",
                    })
                    rb_id = rb_resp["route"]["routeId"]
                    rb_ver = rb_resp["route"]["version"]
                    cv = rb_resp["configVersion"]

                    # Select B as primary and explicitly configure A as summary route.
                    c_sel, sel_b = srv_pes_sum.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": rb_id,
                        "modelId": "main-model-b",
                        "summaryMode": "explicit",
                        "summaryRouteId": ra_id,
                        "summaryModelId": "sum-model-a",
                    })
                    assert c_sel == 200
                    cv = sel_b["configVersion"]

                    # 1) Normal control: primary B != explicit summary A -> main chat hits B (0/1), rollup hits A (1/0), +1 chapter.
                    up_a.reset("simple")
                    up_b.reset("simple")
                    asst_before_c = count_assistant_turns(dpes_sum, sess_id)
                    sc_chat_c, evs_chat_c, raw_chat_c = srv_pes_sum.chat_stream(sess_id, "Bundled Pi split-route main chat to B")
                    asst_after_c = count_assistant_turns(dpes_sum, sess_id)
                    pa_chat_c, pb_chat_c = up_a.snapshot(), up_b.snapshot()
                    ch_before = count_chapters(dpes_sum, sess_id)
                    c_ctrl, b_ctrl = srv_pes_sum.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                    ch_after = count_chapters(dpes_sum, sess_id)
                    pa_c, pb_c = up_a.snapshot(), up_b.snapshot()
                    auth_ok_c = (
                        len(pa_chat_c) == 0 and len(pb_chat_c) == 1
                        and pb_chat_c[0].auth_header == "Bearer sk-p1-fake-expsum-pi-b"
                        and len(pa_c) == 1 and len(pb_c) == 1
                        and pa_c[0].auth_header == "Bearer sk-p1-fake-expsum-pi-a"
                    )
                    ok_ctrl = (
                        sc_chat_c == 200 and (asst_after_c - asst_before_c) == 1
                        and c_ctrl == 200 and (ch_after - ch_before) == 1
                        and auth_ok_c
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-ExplicitSummary-Control",
                        group="G1",
                        run_path="pi_rpc/http primary=B explicit summary=A -> chat(B) + rollup(A)",
                        expected_a=1, actual_a=len(pa_c),
                        expected_b=1, actual_b=len(pb_c),
                        auth_matched=auth_ok_c,
                        target_error=extract_sse_error(evs_chat_c, raw_chat_c) or ("" if c_ctrl == 200 else str(b_ctrl)),
                        assistant_commit_delta=ch_after - ch_before,
                        passed=ok_ctrl,
                        detail="Bundled Pi control (primary B, explicit summary A): main chat -> B (0/1, B key, +1 turn), summary -> A (1/0, A key, +1 chapter)",
                    ))

                    # 2) Delete B -> activeSelection empty, explicit summary A preserved, rollup blocked.
                    c_del, del_b = srv_pes_sum.request("DELETE", f"/api/routes?routeId={rb_id}&version={rb_ver}")
                    assert c_del == 200
                    cv = del_b["configVersion"]
                    _, st_empty = srv_pes_sum.request("GET", "/api/routes")
                    sel_empty = st_empty["activeSelection"]
                    preserved_after_del = (
                        sel_empty.get("routeId") == ""
                        and sel_empty.get("modelId") == ""
                        and sel_empty.get("summaryStatus") == "explicit"
                        and sel_empty.get("summaryRouteId") == ra_id
                        and sel_empty.get("summaryModelId") == "sum-model-a"
                    )
                    up_a.reset("simple")
                    up_b.reset("simple")
                    ch_before = count_chapters(dpes_sum, sess_id)
                    c_blk, b_blk = srv_pes_sum.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                    ch_after = count_chapters(dpes_sum, sess_id)
                    pa_blk, pb_blk = up_a.snapshot(), up_b.snapshot()
                    err_blk = str(b_blk.get("error", "")) if isinstance(b_blk, dict) else str(b_blk)
                    ok_blk = (
                        preserved_after_del
                        and c_blk == 400
                        and ("no_active_route" in err_blk or "model_not_selected" in err_blk)
                        and len(pa_blk) == 0 and len(pb_blk) == 0
                        and (ch_after - ch_before) == 0
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-ExplicitSummary-Blocked",
                        group="G1",
                        run_path="pi_rpc/http delete primary B (explicit summary A preserved) -> POST /api/sessions/chapters/rollup",
                        expected_a=0, actual_a=len(pa_blk),
                        expected_b=0, actual_b=len(pb_blk),
                        auth_matched=preserved_after_del,
                        target_error=err_blk,
                        assistant_commit_delta=ch_after - ch_before,
                        passed=ok_blk,
                        detail="Bundled Pi empty primary blocks explicit summary rollup: 400 no_active_route, 0/0 pkts, 0 chapters, explicit config preserved",
                    ))
                finally:
                    srv_pes_sum.stop()

                # 3) Restart on same data dir -> still blocked, explicit summary preserved -> re-select A recovers.
                srv_pes_sum2 = TavernInstance(binary, dpes_sum, runtime_dir=runtime_dir)
                srv_pes_sum2.start()
                try:
                    _, st_restart = srv_pes_sum2.request("GET", "/api/routes")
                    sel_rst = st_restart["activeSelection"]
                    cv = st_restart["configVersion"]
                    preserved_after_rst = (
                        sel_rst.get("routeId") == ""
                        and sel_rst.get("modelId") == ""
                        and sel_rst.get("summaryStatus") == "explicit"
                        and sel_rst.get("summaryRouteId") == ra_id
                        and sel_rst.get("summaryModelId") == "sum-model-a"
                    )
                    up_a.reset("simple")
                    up_b.reset("simple")
                    ch_before = count_chapters(dpes_sum, sess_id)
                    c_rst, b_rst = srv_pes_sum2.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                    ch_after = count_chapters(dpes_sum, sess_id)
                    pa_rst, pb_rst = up_a.snapshot(), up_b.snapshot()
                    err_rst = str(b_rst.get("error", "")) if isinstance(b_rst, dict) else str(b_rst)
                    ok_rst = (
                        preserved_after_rst
                        and c_rst == 400
                        and ("no_active_route" in err_rst or "model_not_selected" in err_rst)
                        and len(pa_rst) == 0 and len(pb_rst) == 0
                        and (ch_after - ch_before) == 0
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-ExplicitSummary-RestartBlocked",
                        group="G1",
                        run_path="pi_rpc/http restart -> empty primary (explicit summary A preserved) -> POST /api/sessions/chapters/rollup",
                        expected_a=0, actual_a=len(pa_rst),
                        expected_b=0, actual_b=len(pb_rst),
                        auth_matched=preserved_after_rst,
                        target_error=err_rst,
                        assistant_commit_delta=ch_after - ch_before,
                        passed=ok_rst,
                        detail="Bundled Pi after restart: empty primary still blocks explicit summary rollup (0/0 pkts, 0 chapters, explicit config preserved)",
                    ))

                    # 4) Explicitly re-select A as primary (without touching summaryMode) -> explicit summary preserved & recovers.
                    c_re, _ = srv_pes_sum2.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": ra_id,
                        "modelId": "sum-model-a",
                    })
                    assert c_re == 200
                    _, st_rec = srv_pes_sum2.request("GET", "/api/routes")
                    sel_rec = st_rec["activeSelection"]
                    preserved_after_rec = (
                        sel_rec.get("routeId") == ra_id
                        and sel_rec.get("summaryStatus") == "explicit"
                        and sel_rec.get("summaryRouteId") == ra_id
                        and sel_rec.get("summaryModelId") == "sum-model-a"
                    )
                    up_a.reset("simple")
                    up_b.reset("simple")
                    ch_before = count_chapters(dpes_sum, sess_id)
                    c_rec, b_rec = srv_pes_sum2.request("POST", "/api/sessions/chapters/rollup", {"sessionId": sess_id})
                    ch_after = count_chapters(dpes_sum, sess_id)
                    pa_rec, pb_rec = up_a.snapshot(), up_b.snapshot()
                    auth_ok_rec = len(pa_rec) == 1 and pa_rec[0].auth_header == "Bearer sk-p1-fake-expsum-pi-a"
                    ok_rec = (
                        preserved_after_rec
                        and c_rec == 200
                        and len(pa_rec) == 1 and len(pb_rec) == 0
                        and auth_ok_rec
                        and (ch_after - ch_before) == 1
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-EmptySelection-ExplicitSummary-ReselectRecovers",
                        group="G1",
                        run_path="pi_rpc/http POST /api/routes/select(A) -> POST /api/sessions/chapters/rollup",
                        expected_a=1, actual_a=len(pa_rec),
                        expected_b=0, actual_b=len(pb_rec),
                        auth_matched=auth_ok_rec and preserved_after_rec,
                        target_error="" if c_rec == 200 else str(b_rec),
                        assistant_commit_delta=ch_after - ch_before,
                        passed=ok_rec,
                        detail="Bundled Pi after explicit primary re-select A: explicit summary preserved & rollup recovers (1/0 pkts, +1 chapter)",
                    ))
                finally:
                    srv_pes_sum2.stop()

            # Bundled Pi: Mid-turn empty primary selection during cross-route tool continuation (4 cases)
            for mt_case_suffix, mt_mode in [
                ("DeletePrimaryBBlocksA", "delete_primary_b"),
                ("ControlNoDelete", "no_delete"),
                ("ControlDeleteTargetA", "delete_target_a"),
                ("ControlDeleteUnrelatedB", "delete_unrelated_b"),
            ]:
                with tempfile.TemporaryDirectory(prefix=f"p1-midturn-pi-{mt_mode}-") as tmp:
                    dpmt = Path(tmp)
                    create_legacy_db(dpmt, {
                        "runtimeMode": "pi_rpc",
                        "providerType": "openai",
                        "baseUrl": up_a.base_url,
                        "apiKey": "sk-p1-fake-mt-pi-a",
                        "defaultModel": "same-model",
                        "modelsSource": "",
                    })
                    srv_pmt = TavernInstance(binary, dpmt, runtime_dir=runtime_dir)
                    srv_pmt.start()
                    try:
                        sess_id = seed_card_and_session(dpmt)
                        _, rs0 = srv_pmt.request("GET", "/api/routes")
                        ra_id = rs0["routes"][0]["routeId"]
                        ra_ver = rs0["routes"][0]["version"]
                        cv = rs0["configVersion"]
                        c_rb, rb_resp = srv_pmt.request("POST", "/api/routes", {
                            "configVersion": cv,
                            "displayName": "MidTurnPi B",
                            "kind": "custom",
                            "api": "openai-completions",
                            "baseUrl": up_b.base_url,
                            "authMode": "required",
                            "defaultModel": "same-model",
                            "apiKey": "sk-p1-fake-mt-pi-b",
                        })
                        assert c_rb in (200, 201)
                        rb_id = rb_resp["route"]["routeId"]
                        rb_ver = rb_resp["route"]["version"]
                        cv = rb_resp["configVersion"]

                        c_sa, sa_resp = srv_pmt.request("POST", "/api/routes/select", {
                            "configVersion": cv,
                            "routeId": ra_id,
                            "modelId": "same-model",
                        })
                        assert c_sa == 200
                        cv = sa_resp["configVersion"]
                        old_window_model_a = f"pt-rt-{ra_id}/same-model"
                        if mt_mode != "delete_unrelated_b":
                            c_sb, sb_resp = srv_pmt.request("POST", "/api/routes/select", {
                                "configVersion": cv,
                                "routeId": rb_id,
                                "modelId": "same-model",
                            })
                            assert c_sb == 200
                            cv = sb_resp["configVersion"]

                        hook_info_pi: dict[str, Any] = {
                            "del_code": None,
                            "active_after_del": None,
                            "pkts_at_delete": 0,
                        }

                        def _mt_pi_hook() -> None:
                            if mt_mode == "no_delete":
                                hook_info_pi["pkts_at_delete"] = len(up_a.snapshot())
                                return
                            target_del_id = rb_id if mt_mode in ("delete_primary_b", "delete_unrelated_b") else ra_id
                            target_del_ver = rb_ver if mt_mode in ("delete_primary_b", "delete_unrelated_b") else ra_ver
                            dc, _ = srv_pmt.request("DELETE", f"/api/routes?routeId={urllib.parse.quote(target_del_id)}&version={target_del_ver}")
                            hook_info_pi["del_code"] = dc
                            _, rs_after = srv_pmt.request("GET", "/api/routes")
                            hook_info_pi["active_after_del"] = rs_after.get("activeSelection", {}).get("routeId", "")
                            hook_info_pi["pkts_at_delete"] = len(up_a.snapshot())

                        up_a.reset("recall_then_reply", hook=_mt_pi_hook)
                        up_b.reset("simple")
                        before = count_assistant_turns(dpmt, sess_id)
                        sc, evs, raw = srv_pmt.chat_stream(
                            sess_id,
                            f"Mid-turn empty primary bundled Pi test ({mt_mode})",
                            model=old_window_model_a,
                        )
                        after = count_assistant_turns(dpmt, sess_id)
                        pa, pb = up_a.snapshot(), up_b.snapshot()
                        err_msg = extract_sse_error(evs, raw)
                        tool_cont_pkts = sum(1 for p in pa if p.has_tool_result)
                        auth_ok = len(pa) >= 1 and all(p.auth_header == "Bearer sk-p1-fake-mt-pi-a" for p in pa)

                        if mt_mode == "delete_primary_b":
                            ok_mt = (
                                hook_info_pi["del_code"] == 200
                                and hook_info_pi["active_after_del"] == ""
                                and hook_info_pi["pkts_at_delete"] == 1
                                and len(pa) == 1 and len(pb) == 0
                                and tool_cont_pkts == 0
                                and auth_ok
                                and (after - before) == 0
                                and ("no_active_route" in err_msg or "model_not_selected" in err_msg)
                            )
                            exp_a = 1
                        elif mt_mode == "delete_target_a":
                            ok_mt = (
                                hook_info_pi["del_code"] == 200
                                and hook_info_pi["active_after_del"] == rb_id
                                and hook_info_pi["pkts_at_delete"] == 1
                                and len(pa) == 1 and len(pb) == 0
                                and tool_cont_pkts == 0
                                and auth_ok
                                and (after - before) == 0
                                and ("route_not_found" in err_msg)
                            )
                            exp_a = 1
                        elif mt_mode == "delete_unrelated_b":
                            ok_mt = (
                                sc == 200
                                and hook_info_pi["del_code"] == 200
                                and hook_info_pi["active_after_del"] == ra_id
                                and hook_info_pi["pkts_at_delete"] == 1
                                and len(pa) == 2 and len(pb) == 0
                                and tool_cont_pkts == 1
                                and auth_ok
                                and (after - before) == 1
                                and err_msg == ""
                            )
                            exp_a = 2
                        else:  # no_delete
                            ok_mt = (
                                sc == 200
                                and hook_info_pi["pkts_at_delete"] == 1
                                and len(pa) == 2 and len(pb) == 0
                                and tool_cont_pkts == 1
                                and auth_ok
                                and (after - before) == 1
                                and err_msg == ""
                            )
                            exp_a = 2

                        reports.append(CaseReport(
                            case_id=f"G1-Pi-MidTurnEmptyPrimary-{mt_case_suffix}",
                            group="G1",
                            run_path=f"pi_rpc/http POST /api/chat/stream(model=A) + mid-turn({mt_mode})",
                            expected_a=exp_a, actual_a=len(pa),
                            expected_b=0, actual_b=len(pb),
                            auth_matched=auth_ok,
                            target_error=err_msg,
                            assistant_commit_delta=after - before,
                            passed=ok_mt,
                            detail=(
                                f"Bundled Pi mid-turn {mt_mode}: at_delete_pkts={hook_info_pi['pkts_at_delete']}, "
                                f"tool_continuation_pkts={tool_cont_pkts}, active_after_del={hook_info_pi['active_after_del']!r}, "
                                f"err={err_msg!r}, commit_delta={after - before}"
                            ),
                        ))
                    finally:
                        srv_pmt.stop()

            # Bundled Pi: Unedited managed control for auth.json rotation + restart (uses ONLY new key v2)
            with tempfile.TemporaryDirectory(prefix="p1-pi-managed-rotctrl-") as tmp:
                dmc = Path(tmp)
                create_legacy_db(dmc, {
                    "runtimeMode": "pi_rpc",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-mc-a-v1",
                    "defaultModel": "same-model",
                    "modelsSource": "",
                })
                srv_mc1 = TavernInstance(binary, dmc, runtime_dir=runtime_dir)
                srv_mc1.start()
                try:
                    sess_id = seed_card_and_session(dmc)
                    _, rs0 = srv_mc1.request("GET", "/api/routes")
                    ra_id = rs0["routes"][0]["routeId"]
                    cv = rs0["configVersion"]
                    _, rb_resp = srv_mc1.request("POST", "/api/routes", {
                        "configVersion": cv,
                        "displayName": "ManagedCtrl B",
                        "kind": "custom",
                        "api": "openai-completions",
                        "baseUrl": up_b.base_url,
                        "authMode": "required",
                        "defaultModel": "same-model",
                        "apiKey": "sk-p1-fake-mc-b-v1",
                    })
                    cv = rb_resp["configVersion"]
                    srv_mc1.request("POST", "/api/routes/select", {
                        "configVersion": cv,
                        "routeId": ra_id,
                        "modelId": "same-model",
                    })
                finally:
                    srv_mc1.stop()

                # Restart without editing auth.json -> managed -> rotate A -> chat uses ONLY v2.
                srv_mc2 = TavernInstance(binary, dmc, runtime_dir=runtime_dir)
                srv_mc2.start()
                try:
                    _, rs1 = srv_mc2.request("GET", "/api/routes")
                    ra_row = next(r for r in rs1["routes"] if r["routeId"] == ra_id)
                    rot_code, rot_body = srv_mc2.request("POST", "/api/routes/credentials", {
                        "routeId": ra_id,
                        "version": ra_row["version"],
                        "action": "set",
                        "apiKey": "sk-p1-fake-mc-a-v2",
                    })
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before1 = count_assistant_turns(dmc, sess_id)
                    sc1, evs1, raw1 = srv_mc2.chat_stream(sess_id, "Managed control rotated A before restart")
                    after1 = count_assistant_turns(dmc, sess_id)
                    pa1, pb1 = up_a.snapshot(), up_b.snapshot()
                finally:
                    srv_mc2.stop()

                # Restart again -> chat STILL uses ONLY v2.
                srv_mc3 = TavernInstance(binary, dmc, runtime_dir=runtime_dir)
                srv_mc3.start()
                try:
                    up_a.reset("simple")
                    up_b.reset("simple")
                    before2 = count_assistant_turns(dmc, sess_id)
                    sc2, evs2, raw2 = srv_mc3.chat_stream(sess_id, "Managed control rotated A after restart")
                    after2 = count_assistant_turns(dmc, sess_id)
                    pa2, pb2 = up_a.snapshot(), up_b.snapshot()
                finally:
                    srv_mc3.stop()

                all_pa = pa1 + pa2
                auth_v2_only = len(all_pa) == 2 and all(p.auth_header == "Bearer sk-p1-fake-mc-a-v2" for p in all_pa)
                ok_mc = (
                    rs1.get("piModelsConfig") == "managed"
                    and rot_code == 200
                    and rot_body.get("piModelsConfig") == "managed"
                    and rot_body.get("piModelsUpdated") is True
                    and sc1 == 200 and sc2 == 200
                    and len(pa1) == 1 and len(pa2) == 1 and len(pb1) == 0 and len(pb2) == 0
                    and auth_v2_only
                    and (after1 - before1) == 1 and (after2 - before2) == 1
                )
                reports.append(CaseReport(
                    case_id="G4-Pi-ManagedAuth-UneditedControl-Rotate-And-Restart",
                    group="G4",
                    run_path="pi_rpc/http unedited managed auth.json + rotate A + restart",
                    expected_a=2, actual_a=len(all_pa),
                    expected_b=0, actual_b=len(pb1) + len(pb2),
                    auth_matched=auth_v2_only,
                    target_error="",
                    assistant_commit_delta=(after1 - before1) + (after2 - before2),
                    passed=ok_mc,
                    detail="Bundled Pi unedited managed control: rotate A uses ONLY new v2 key before & after restart (0 old-key pkts)",
                ))

            with tempfile.TemporaryDirectory(prefix="p1-pi-manual-") as tmp:
                dpm = Path(tmp)
                create_legacy_db(dpm, {
                    "runtimeMode": "pi_rpc",
                    "providerType": "openai",
                    "baseUrl": up_a.base_url,
                    "apiKey": "sk-p1-fake-pi-manual-v1",
                    "defaultModel": "custom-hand/hand-1",
                    "modelsSource": "",
                })
                pi_dir = dpm / "pi"
                pi_dir.mkdir(parents=True, exist_ok=True)
                manual_cfg = {
                    "providers": {
                        "custom-hand": {
                            "api": "openai-completions",
                            "baseUrl": up_a.base_url,
                            "apiKey": "sk-p1-fake-pi-manual-v1",
                            "models": [{"id": "hand-1"}],
                        }
                    }
                }
                manual_bytes = (json.dumps(manual_cfg, indent=2) + "\n").encode("utf-8")
                manual_file = pi_dir / "models.json"
                manual_file.write_bytes(manual_bytes)
                before_sha = sha256_bytes(manual_bytes)

                srv_pm = TavernInstance(binary, dpm, runtime_dir=runtime_dir)
                srv_pm.start()
                try:
                    sess_id = seed_card_and_session(dpm)
                    _, rstate = srv_pm.request("GET", "/api/routes")
                    r_leg = rstate["routes"][0]
                    man_revoke_res: dict[str, Any] = {}

                    def man_revoke_hook() -> None:
                        rc, rb = srv_pm.request("POST", "/api/routes/credentials", {
                            "routeId": r_leg["routeId"],
                            "version": r_leg["version"],
                            "action": "revoke",
                        })
                        man_revoke_res["code"] = rc
                        man_revoke_res["body"] = rb

                    up_a.reset("recall_then_reply", hook=man_revoke_hook)
                    up_b.reset("simple")
                    before = count_assistant_turns(dpm, sess_id)
                    sc, evs, raw = srv_pm.chat_stream(sess_id, "Bundled Pi manual mid-turn revoke test")
                    after = count_assistant_turns(dpm, sess_id)
                    pa, pb = up_a.snapshot(), up_b.snapshot()
                    err_msg = extract_sse_error(evs, raw)
                    after_sha = sha256_bytes(manual_file.read_bytes())
                    auth_ok = len(pa) == 1 and pa[0].auth_header == "Bearer sk-p1-fake-pi-manual-v1"
                    ok_pm = (
                        man_revoke_res.get("code") == 200
                        and len(pa) == 1 and len(pb) == 0
                        and auth_ok
                        and (after - before) == 0
                        and err_msg != ""
                        and before_sha == after_sha
                    )
                    reports.append(CaseReport(
                        case_id="G1-Pi-Manual-MidTurn-Revoke-Before-Continuation",
                        group="G1",
                        run_path="pi_rpc/http manual models.json chat/stream + credentials(revoke)",
                        expected_a=1, actual_a=len(pa),
                        expected_b=0, actual_b=len(pb),
                        auth_matched=auth_ok,
                        target_error=err_msg,
                        assistant_commit_delta=after - before,
                        passed=ok_pm,
                        detail="Bundled Pi manual models.json mid-turn revoke: 1 pkt, 0 continuation, 0 commit, manual SHA unchanged",
                    ))
                finally:
                    srv_pm.stop()

    finally:
        up_a.close()
        up_b.close()

    return reports


def main() -> int:
    parser = argparse.ArgumentParser(description="P1 formal HTTP acceptance harness (0 external requests)")
    parser.add_argument("--binary", required=True, help="Path to freshly built pi-tavern binary")
    parser.add_argument("--runtime", default="", help="Optional path to isolated bundled Pi runtime directory")
    parser.add_argument("--json-out", default="", help="Optional path to write sanitized JSON summary")
    args = parser.parse_args()

    if not os.path.isfile(args.binary):
        print(f"ERROR: binary not found: {args.binary}", file=sys.stderr)
        return 2

    reports = run_all(args.binary, runtime_dir=args.runtime)
    failed = [r for r in reports if not r.passed]

    print("| Case | Group | Run Path | Exp A/B | Act A/B | Auth Match | Target Error | Asst Δ | Status |")
    print("|---|---|---|---|---|---|---|---|---|")
    for r in reports:
        status = "PASS" if r.passed else "FAIL"
        err_disp = (r.target_error or "-").replace("|", "/").replace("\n", " ")[:60]
        print(
            f"| {r.case_id} | {r.group} | {r.run_path} | {r.expected_a}/{r.expected_b} | "
            f"{r.actual_a}/{r.actual_b} | {r.auth_matched} | {err_disp} | {r.assistant_commit_delta} | {status} |"
        )
        if not r.passed:
            print(f"  FAIL DETAIL [{r.case_id}]: {r.detail} (err={r.target_error})", file=sys.stderr)

    print(f"\nSummary: {len(reports) - len(failed)}/{len(reports)} passed (external_requests=0, cost=$0)")

    if args.json_out:
        Path(args.json_out).write_text(
            json.dumps(
                {
                    "external_requests": 0,
                    "cost_usd": 0,
                    "passed": len(reports) - len(failed),
                    "total": len(reports),
                    "cases": [r.__dict__ for r in reports],
                },
                indent=2,
            ),
            encoding="utf-8",
        )

    return 1 if failed else 0


if __name__ == "__main__":
    raise SystemExit(main())
