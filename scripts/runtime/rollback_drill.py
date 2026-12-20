"""Packaged-runtime upgrade/rollback/damage drill against a real built exe.

Uses hardlinks in a temporary directory under dist/ so no runtime bytes are copied.
Run after building dist/pi-tavern-dev.exe and assembling the Windows runtime.
"""
from __future__ import annotations

import argparse
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
EXE = ROOT / "dist/pi-tavern-dev.exe"
RUNTIME = ROOT / "dist/runtime/windows-x64/pi-1.3.0-node-22.21.0"
DRILL: Path


def link_tree(src: Path, dst: Path) -> None:
    for path in src.rglob("*"):
        target = dst / path.relative_to(src)
        if path.is_dir():
            target.mkdir(parents=True, exist_ok=True)
        else:
            target.parent.mkdir(parents=True, exist_ok=True)
            os.link(path, target)


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def probe_status() -> dict:
    port = free_port()
    env = {k: v for k, v in os.environ.items() if k not in ("PI_TAVERN_PI_RUNTIME", "PI_TAVERN_PI_BIN", "PI_CODING_AGENT_DIR")}
    proc = subprocess.Popen(
        [str(DRILL / "pi-tavern-dev.exe"), "--data-dir", str(DRILL / "data"), "--web", f"127.0.0.1:{port}"],
        env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )
    try:
        end = time.time() + 60
        while time.time() < end:
            try:
                with urllib.request.urlopen(f"http://127.0.0.1:{port}/api/pi/status", timeout=2) as res:
                    return json.load(res)["pi"]
            except Exception:
                time.sleep(0.2)
        raise RuntimeError("packaged exe did not answer /api/pi/status")
    finally:
        subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(0.5)


def api(base: str, path: str, data: dict | None = None):
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(base + "/api/" + path, body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=10) as res:
        return json.load(res)


def launch():
    port = free_port()
    env = {k: v for k, v in os.environ.items() if k not in ("PI_TAVERN_PI_RUNTIME", "PI_TAVERN_PI_BIN", "PI_CODING_AGENT_DIR")}
    proc = subprocess.Popen(
        [str(DRILL / "pi-tavern-dev.exe"), "--data-dir", str(DRILL / "data"), "--web", f"127.0.0.1:{port}"],
        env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
    )
    base = f"http://127.0.0.1:{port}"
    end = time.time() + 60
    while time.time() < end:
        try:
            api(base, "health")
            return proc, base
        except Exception:
            time.sleep(0.2)
    subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    raise RuntimeError("packaged exe did not answer /api/health")


def power_loss_drill(platform: Path, pointer: Path) -> None:
    """Kill the server process tree without shutdown right after a committed write, then restart."""
    import sqlite3

    proc, base = launch()
    try:
        sid = api(base, "sessions", {"cardId": "__scratch__", "title": "PowerLoss", "ephemeral": False})["session"]["id"]
        api(base, "sessions/turn", {"sessionId": sid, "role": "user", "content": "power-loss-marker"})
        # Hard kill: no graceful HTTP shutdown, no WAL checkpoint on close.
        subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        proc.wait(timeout=10)
    finally:
        if proc.poll() is None:
            subprocess.run(["taskkill", "/PID", str(proc.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    # Simulate an upgrade interrupted mid-copy: active.txt points at a version tree missing most files.
    partial = platform / "v3"
    partial.mkdir()
    shutil.copy2(RUNTIME / "manifest.json", partial / "manifest.json")
    pointer.write_text("windows-x64/v3" + chr(10), encoding="utf-8")
    s_partial = probe_status()
    assert not s_partial["available"] and "内置 Pi 运行时" in s_partial.get("error", ""), s_partial
    print("interrupted_upgrade_fail_closed", json.dumps({k: s_partial.get(k) for k in ("available", "source")} | {"error": s_partial.get("error", "")[:60]}, ensure_ascii=False))
    pointer.write_text("windows-x64/v1" + chr(10), encoding="utf-8")
    proc2, base2 = launch()
    try:
        status = api(base2, "pi/status")["pi"]
        assert status["available"] and status["source"] == "bundled", status
        detail = api(base2, f"sessions/detail?id={sid}")
        assert detail.get("session", {}).get("title") == "PowerLoss", detail.get("session")
        assert any(t.get("content") == "power-loss-marker" for t in detail["turns"]), detail["turns"]
    finally:
        subprocess.run(["taskkill", "/PID", str(proc2.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(0.5)
    con = sqlite3.connect(DRILL / "data" / "pi-tavern.db")
    try:
        integrity = con.execute("PRAGMA integrity_check").fetchone()[0]
    finally:
        con.close()
    assert integrity == "ok", integrity
    print("power_loss_recovered", json.dumps({"session": "PowerLoss", "integrity_check": integrity, "upgrade_rollback": "v1"}, ensure_ascii=False))


def main() -> int:
    global DRILL, EXE, RUNTIME
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', type=Path, default=EXE)
    parser.add_argument('--runtime', type=Path, default=RUNTIME)
    args = parser.parse_args()
    EXE, RUNTIME = args.binary.resolve(), args.runtime.resolve()
    if not __debug__:
        parser.error('assertions must be enabled for this drill')
    if hasattr(sys.stdout, "reconfigure"):
        sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    for required in (EXE, RUNTIME / "manifest.json"):
        if not required.is_file():
            print(f"missing prerequisite: {required}", file=sys.stderr)
            return 2
    work = ROOT / 'dist'
    if work.resolve().is_relative_to(RUNTIME):
        parser.error('the temporary drill must be outside the runtime')
    work.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='rollback-', dir=work) as tmp:
        DRILL = Path(tmp)
        os.link(EXE, DRILL / "pi-tavern-dev.exe")
        platform = DRILL / "runtime" / "windows-x64"
        for name in ("v1", "v2"):
            link_tree(RUNTIME, platform / name)
        pointer = DRILL / "runtime" / "active.txt"
        pointer.write_text("windows-x64/v1\n", encoding="utf-8")
        s1 = probe_status()
        assert s1["available"] and s1["source"] == "bundled", s1
        sample = lambda s: {k: s.get(k) for k in ("available", "source", "version", "nodeVersion")}
        print("v1_active", json.dumps(sample(s1), ensure_ascii=False))
        pointer.write_text("windows-x64/v2\n", encoding="utf-8")
        s2 = probe_status()
        assert s2["available"] and s2["source"] == "bundled", s2
        print("v2_active", json.dumps(sample(s2), ensure_ascii=False))
        # Simulate a damaged update, then roll back to the preserved previous version.
        os.unlink(platform / "v2" / "node" / "node.exe")
        s3 = probe_status()
        assert not s3["available"] and "内置 Pi 运行时" in s3.get("error", ""), s3
        print("damaged_v2_fail_closed", json.dumps(sample(s3) | {"error": s3.get("error", "")[:80]}, ensure_ascii=False))
        pointer.write_text("windows-x64/v1\n", encoding="utf-8")
        s4 = probe_status()
        assert s4["available"] and s4["source"] == "bundled", s4
        print("rollback_v1", json.dumps(sample(s4), ensure_ascii=False))
        power_loss_drill(platform, pointer)
        print("POWER_LOSS_DRILL_PASS")
    print("ROLLBACK_DRILL_PASS")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
