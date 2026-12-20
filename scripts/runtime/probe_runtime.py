#!/usr/bin/env python3
"""B0 probe: run the assembled Node + Pi runtime from an extracted archive.

The probe uses a fresh temporary user profile, an empty PATH containing only a
sentinel, a synthetic local-only model fixture, and a trusted test extension that
is shipped inside the runtime tree. It never sends a model prompt, touches the
real data directory, or imports personal Pi configuration.
"""

from __future__ import annotations

import argparse
import json
import os
import platform
import queue
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import zipfile
from pathlib import Path
from typing import Any

import psutil

sys.path.insert(0, str(Path(__file__).resolve().parent))
from runtime_common import (  # noqa: E402
    MANIFEST_NAME,
    iter_files,
    median_max,
    sha256_file,
    tree_digest,
    verify_runtime,
)

HERE = Path(__file__).resolve().parent
PROJECT_ROOT = HERE.parent.parent
DEFAULT_RUNTIME = PROJECT_ROOT / "dist" / "runtime" / "windows-x64" / "pi-1.3.0-node-22.21.0"
DEFAULT_APP_EXE = PROJECT_ROOT / "dist" / "pi-tavern-dev.exe"

FIXTURE_PROVIDER = "pt-qa"
FIXTURE_MODEL_ID = "probe"
FIXTURE_MODELS = {
    "providers": {
        FIXTURE_PROVIDER: {
            "baseUrl": "http://127.0.0.1:1/v1",
            "api": "openai-completions",
            "apiKey": "fixture-only",
            "models": [{"id": FIXTURE_MODEL_ID, "name": "QA probe"}],
        }
    }
}


class ProbeFailure(RuntimeError):
    pass


def run_git(args: list[str]) -> str:
    try:
        proc = subprocess.run(["git", *args], cwd=PROJECT_ROOT, capture_output=True, text=True, timeout=10)
        return proc.stdout.strip() if proc.returncode == 0 else ""
    except (OSError, subprocess.SubprocessError):
        return ""


def zip_tree_with_app(runtime: Path, app_exe: Path | None, archive: Path) -> None:
    """Zip the Go host (if present) and runtime tree into one distribution archive."""
    with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
        if app_exe is not None:
            zf.write(app_exe, "app/pi-tavern.exe")
        for path in iter_files(runtime, exclude=()):
            rel = path.relative_to(runtime).as_posix()
            zf.write(path, f"runtime/{rel}")


def zip_single_file(path: Path, archive: Path, arcname: str) -> None:
    with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
        zf.write(path, arcname)


def write_fixture(agent_dir: Path) -> Path:
    agent_dir.mkdir(parents=True, exist_ok=True)
    models_path = agent_dir / "models.json"
    models_path.write_text(json.dumps(FIXTURE_MODELS), encoding="utf-8")
    return models_path


def make_env(home: Path, temp_dir: Path, agent_dir: Path, sentinel_dir: Path) -> dict[str, str]:
    env = {
        "HOME": str(home),
        "USERPROFILE": str(home),
        "TEMP": str(temp_dir),
        "TMP": str(temp_dir),
        "PI_CODING_AGENT_DIR": str(agent_dir),
        "PATH": str(sentinel_dir),
        "NODE_OPTIONS": "",
    }
    for key in ("SystemRoot", "WINDIR", "COMSPEC"):
        if key in os.environ:
            env[key] = os.environ[key]
    return env


def make_sentinel_dir(sentinel_dir: Path) -> list[str]:
    sentinel_dir.mkdir(parents=True, exist_ok=True)
    system_root = Path(os.environ.get("SystemRoot", r"C:\Windows"))
    where = system_root / "System32" / "where.exe"
    if where.is_file():
        shutil.copy2(where, sentinel_dir / "node.exe")
    (sentinel_dir / "pi.cmd").write_text("@exit /b 97\r\n", encoding="ascii")
    return sorted(p.name for p in sentinel_dir.iterdir())


def memory_sample(proc: subprocess.Popen) -> dict[str, Any]:
    try:
        root = psutil.Process(proc.pid)
        members = [root] + root.children(recursive=True)
        private = peak_wset = rss = 0
        for item in members:
            try:
                info = item.memory_info()
            except psutil.Error:
                continue
            private += int(getattr(info, "private", 0) or 0)
            peak_wset += int(getattr(info, "peak_wset", getattr(info, "rss", 0)) or 0)
            rss += int(getattr(info, "rss", getattr(info, "wset", 0)) or 0)
        return {"processCount": len(members), "privateBytes": private, "peakWorkingSetBytes": peak_wset, "rssBytes": rss}
    except psutil.Error as exc:
        raise ProbeFailure(f"cannot sample process memory: {exc}") from exc


def _reader(stream, q: "queue.Queue[tuple[float, bytes] | None]") -> None:
    try:
        while True:
            line = stream.readline()
            if not line:
                break
            q.put((time.perf_counter(), line))
    finally:
        q.put(None)


def _stderr_reader(stream, sink: dict[str, Any]) -> None:
    try:
        while True:
            data = stream.read(4096)
            if not data:
                break
            if len(sink["bytes"]) < 8192:
                sink["bytes"] += data[: 8192 - len(sink["bytes"])]
            sink["total"] += len(data)
    except OSError:
        pass


def inspect_process(proc: subprocess.Popen, node_path: Path, entry_path: Path, extracted_root: Path) -> dict[str, Any]:
    try:
        ps = psutil.Process(proc.pid)
        image = Path(ps.exe()).resolve()
        cmdline = ps.cmdline()
    except psutil.Error as exc:
        raise ProbeFailure(f"cannot inspect child process: {exc}") from exc
    image_rel = None
    try:
        image_rel = image.relative_to(extracted_root.resolve()).as_posix()
    except ValueError:
        pass
    cli_arg = str(cmdline[1]) if len(cmdline) > 1 else ""
    try:
        cli_rel = Path(cli_arg).resolve().relative_to(extracted_root.resolve()).as_posix()
    except (OSError, ValueError):
        cli_rel = None
    if image_rel is None or os.path.normcase(str(image)) != os.path.normcase(str(node_path.resolve())):
        raise ProbeFailure(f"child executable is not the bundled node: {image}")
    if cli_rel is None or os.path.normcase(str(Path(cli_arg).resolve())) != os.path.normcase(str(entry_path.resolve())):
        raise ProbeFailure(f"child entry is not the bundled Pi CLI: {cli_arg}")
    return {
        "executableRelativeToRuntime": image_rel,
        "entryRelativeToRuntime": cli_rel,
        "usesBundledNode": True,
        "usesBundledCli": True,
    }


def run_once(
    runtime: Path,
    manifest: dict[str, Any],
    index: int,
    kind: str,
    idle_seconds: float,
    timeout: float,
    cwd: Path,
    home: Path,
    temp_dir: Path,
    agent_dir: Path,
    sentinel_dir: Path,
) -> dict[str, Any]:
    node_path = runtime / manifest["node"]["path"]
    entry_path = runtime / manifest["pi"]["entryPath"]
    ext_manifest = next((e for e in manifest["trustedExtensions"] if e["name"] == "b0-probe"), None)
    if ext_manifest is None:
        raise ProbeFailure("manifest has no b0-probe extension")
    extension_path = runtime / ext_manifest["path"]
    child_env = make_env(home, temp_dir, agent_dir, sentinel_dir)
    # B0 uses only supported RPC flags. The baseline's "--sysprompt none" rejection
    # is recorded in docs/RUNTIME_DESIGN.md and is fixed separately in B1.
    cmd = [
        str(node_path),
        str(entry_path),
        "--mode", "rpc",
        "--no-session",
        "--no-builtin-tools",
        "--no-context-files",
        "--no-skills",
        "-e", str(extension_path),
    ]
    creationflags = getattr(subprocess, "CREATE_NO_WINDOW", 0) if os.name == "nt" else 0
    started = time.perf_counter()
    proc = subprocess.Popen(
        cmd,
        cwd=str(cwd),
        env=child_env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        creationflags=creationflags,
    )
    out_q: "queue.Queue[tuple[float, bytes] | None]" = queue.Queue()
    err_sink: dict[str, Any] = {"bytes": b"", "total": 0}
    out_thread = threading.Thread(target=_reader, args=(proc.stdout, out_q), daemon=True)
    err_thread = threading.Thread(target=_stderr_reader, args=(proc.stderr, err_sink), daemon=True)
    out_thread.start()
    err_thread.start()

    responses: dict[str, tuple[float, dict[str, Any]]] = {}
    extra_records = 0
    forced_kill = False
    descendant_pids: list[int] = []
    result: dict[str, Any] = {"runIndex": index, "kind": kind}
    try:
        commands = [
            {"id": "b0-state", "type": "get_state"},
            {"id": "b0-models", "type": "get_available_models"},
            {"id": "b0-commands", "type": "get_commands"},
        ]
        for item in commands:
            assert proc.stdin is not None
            proc.stdin.write((json.dumps(item) + "\n").encode("utf-8"))
        proc.stdin.flush()
        pending = {item["id"]: item["type"] for item in commands}
        deadline = started + timeout
        while pending:
            remaining = deadline - time.perf_counter()
            if remaining <= 0:
                raise ProbeFailure(f"timeout waiting for RPC responses: {sorted(pending)}")
            try:
                item = out_q.get(timeout=remaining)
            except queue.Empty as exc:
                raise ProbeFailure("timeout waiting for RPC stdout") from exc
            if item is None:
                raise ProbeFailure("Pi closed stdout before all RPC responses arrived")
            ts, raw = item
            try:
                record = json.loads(raw.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                raise ProbeFailure(f"non-JSON stdout record: {raw[:200]!r}") from exc
            if record.get("type") != "response":
                extra_records += 1
                continue
            rid = record.get("id")
            if rid not in pending:
                raise ProbeFailure(f"unexpected response id {rid!r}: {record.get('command')}")
            expected_command = pending.pop(rid)
            if record.get("command") != expected_command or not record.get("success"):
                raise ProbeFailure(f"RPC command failed: {json.dumps(record, ensure_ascii=False)[:500]}")
            responses[expected_command] = (ts, record)

        state = responses["get_state"][1].get("data", {})
        model = state.get("model") or {}
        if model.get("provider") != FIXTURE_PROVIDER or model.get("id") != FIXTURE_MODEL_ID:
            raise ProbeFailure(f"get_state did not use synthetic fixture model: {model}")
        models = responses["get_available_models"][1].get("data", {}).get("models", [])
        fixture = [m for m in models if m.get("provider") == FIXTURE_PROVIDER and m.get("id") == FIXTURE_MODEL_ID]
        if not fixture:
            raise ProbeFailure("get_available_models omitted the synthetic fixture")
        command_list = responses["get_commands"][1].get("data", {}).get("commands", [])
        probe_cmd = next((c for c in command_list if c.get("name") == "b0-probe"), None)
        if not probe_cmd or probe_cmd.get("source") != "extension":
            raise ProbeFailure("trusted probe extension command was not discovered")
        source_path = ((probe_cmd.get("sourceInfo") or {}).get("path"))
        if not source_path or os.path.normcase(str(Path(source_path).resolve())) != os.path.normcase(str(extension_path.resolve())):
            raise ProbeFailure(f"extension source path mismatch: {source_path!r}")

        proc_info = inspect_process(proc, node_path, entry_path, runtime)
        time.sleep(0.25)
        if proc.poll() is not None:
            raise ProbeFailure(f"Pi exited early with code {proc.returncode}")
        ready_memory = memory_sample(proc)
        result.update({
            "command": cmd[2:],
            "spawnToStateResponseMs": round((responses["get_state"][0] - started) * 1000, 2),
            "spawnToModelsResponseMs": round((responses["get_available_models"][0] - started) * 1000, 2),
            "spawnToCommandsResponseMs": round((responses["get_commands"][0] - started) * 1000, 2),
            "stateModel": f"{model.get('provider')}/{model.get('id')}",
            "availableModelCount": len(models),
            "fixtureModelFound": True,
            "extensionLoaded": True,
            "extensionName": probe_cmd.get("name"),
            "extensionSourceRelativeToRuntime": extension_path.relative_to(runtime).as_posix(),
            **proc_info,
            "memoryReady": ready_memory,
            "idleSeconds": idle_seconds,
        })

        if idle_seconds > 0:
            idle_deadline = time.perf_counter() + idle_seconds
            while time.perf_counter() < idle_deadline:
                if proc.poll() is not None:
                    raise ProbeFailure(f"Pi exited during idle wait with code {proc.returncode}")
                time.sleep(min(1.0, max(0.01, idle_deadline - time.perf_counter())))
            if proc.poll() is not None:
                raise ProbeFailure("Pi exited during idle wait")
            result["memoryAfterIdle"] = memory_sample(proc)
        else:
            result["memoryAfterIdle"] = None

        ps = psutil.Process(proc.pid)
        descendant_pids = [c.pid for c in ps.children(recursive=True)]
        shutdown_start = time.perf_counter()
        assert proc.stdin is not None
        proc.stdin.close()
        try:
            exit_code = proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            forced_kill = True
            for child in psutil.Process(proc.pid).children(recursive=True):
                try:
                    child.kill()
                except psutil.Error:
                    pass
            proc.kill()
            exit_code = proc.wait(timeout=5)
        result["shutdownMs"] = round((time.perf_counter() - shutdown_start) * 1000, 2)
        result["exitCode"] = exit_code
        result["forcedKill"] = forced_kill
        time.sleep(0.15)
        lingering = [pid for pid in descendant_pids if psutil.pid_exists(pid)]
        result["lingeringProcesses"] = len(lingering)
        result["stderrBytes"] = err_sink["total"]
        result["extraStdoutRecords"] = extra_records
        if forced_kill or exit_code != 0 or lingering:
            raise ProbeFailure(
                f"orderly shutdown failed: exit={exit_code} forced={forced_kill} lingering={lingering}"
            )
        # No prints of stderr unless unexpected; expose bounded diagnostic for failure paths.
        result["stderrPreview"] = err_sink["bytes"].decode("utf-8", "replace")[:400] if err_sink["bytes"] else ""
        return result
    except Exception:
        if proc.poll() is None:
            try:
                for child in psutil.Process(proc.pid).children(recursive=True):
                    try:
                        child.kill()
                    except psutil.Error:
                        pass
            except psutil.Error:
                pass
            proc.kill()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                pass
        raise
    finally:
        for thread in (out_thread, err_thread):
            thread.join(timeout=1)
        for stream in (proc.stdin, proc.stdout, proc.stderr):
            try:
                if stream and not stream.closed:
                    stream.close()
            except OSError:
                pass


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runtime", type=Path, default=DEFAULT_RUNTIME, help="Assembled runtime tree (ignored dist output)")
    parser.add_argument("--app-exe", type=Path, default=DEFAULT_APP_EXE, help="Existing Go host exe for size comparison (optional)")
    parser.add_argument("--runs", type=int, default=5, help="Number of independent restarts (minimum 5)")
    parser.add_argument("--idle-seconds", type=float, default=60.0)
    parser.add_argument("--timeout", type=float, default=20.0, help="Per-command RPC deadline in seconds")
    parser.add_argument("--report", type=Path, help="Write raw JSON report here")
    args = parser.parse_args()

    if args.runs < 5:
        parser.error("--runs must be at least 5 for G1")
    if os.name != "nt" or platform.machine().lower() not in ("amd64", "x86_64"):
        raise SystemExit("B0 probe targets Windows x64 only")

    runtime = args.runtime.resolve()
    try:
        manifest = verify_runtime(runtime)
    except ValueError as exc:
        print(f"FAIL preflight manifest verification: {exc}", file=sys.stderr)
        return 1

    temp_base = Path(tempfile.mkdtemp(prefix="pt-b0-probe-"))
    report: dict[str, Any] = {
        "task": "B0",
        "baselineCommit": run_git(["rev-parse", "HEAD"]),
        "os": platform.system(),
        "arch": platform.machine(),
        "python": sys.version.split()[0],
        "psutil": psutil.__version__,
        "isolatedNotes": [
            "Fresh temporary HOME/USERPROFILE/PI_CODING_AGENT_DIR; never uses personal Pi config or real data dir.",
            "Child PATH contains only a sentinel directory; Node and CLI are resolved by absolute bundled paths.",
            "Probe uses synthetic model fixture and sends no model prompt; network generation and paid calls are not exercised.",
            "Extraction uses a fresh Chinese-and-space path; the host machine still has global Node/Pi installed, so a physically clean Windows machine is not tested.",
            "No OS-level network blocking was applied; only local RPC commands were sent.",
        ],
        "manifest": {
            "nodeVersion": manifest["node"]["version"],
            "nodeSha256": manifest["node"]["sha256"],
            "piName": manifest["pi"]["name"],
            "piVersion": manifest["pi"]["version"],
            "piEntrySha256": manifest["pi"]["sha256"],
            "extension": manifest["trustedExtensions"][0]["name"],
            "extensionSha256": manifest["trustedExtensions"][0]["sha256"],
            "runtimeTree": manifest["runtimeTree"],
            "rpcProtocol": manifest["rpcProtocol"],
            "adapterContractVersion": manifest["adapterContractVersion"],
        },
        "sizes": {},
        "runs": [],
        "passed": False,
    }
    app_exe = args.app_exe.resolve() if args.app_exe and args.app_exe.is_file() else None
    try:
        archive = temp_base / "pi-tavern-b0.zip"
        extract_root = temp_base / "运行 时 探针"
        zip_tree_with_app(runtime, app_exe, archive)
        archive_bytes = archive.stat().st_size
        with zipfile.ZipFile(archive) as zf:
            zf.extractall(extract_root)
        extracted_runtime = extract_root / "runtime"
        extracted_app = extract_root / "app" / "pi-tavern.exe"
        verify_runtime(extracted_runtime)

        sizes: dict[str, Any] = {
            "goHostExeBytes": app_exe.stat().st_size if app_exe else None,
            "goHostExeSha256": sha256_file(app_exe) if app_exe else None,
            "extractedRuntimeBytes": manifest["runtimeTree"]["totalBytes"],
            "extractedRuntimeFileCount": manifest["runtimeTree"]["fileCount"],
            "extractedDistributionBytes": manifest["runtimeTree"]["totalBytes"] + (extracted_app.stat().st_size if extracted_app.is_file() else 0),
            "fullZipBytes": archive_bytes,
            "fullZipSha256": sha256_file(archive),
            "zipCompression": "deflated level 6",
            "runtimeZipBytes": None,
            "appOnlyUpdateZipBytes": None,
        }
        runtime_only_zip = temp_base / "runtime-only.zip"
        with zipfile.ZipFile(runtime_only_zip, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
            for path in iter_files(extracted_runtime, exclude=()):
                zf.write(path, path.relative_to(extracted_runtime).as_posix())
        sizes["runtimeZipBytes"] = runtime_only_zip.stat().st_size
        if app_exe:
            update_zip = temp_base / "app-only-update.zip"
            zip_single_file(app_exe, update_zip, "pi-tavern.exe")
            sizes["appOnlyUpdateZipBytes"] = update_zip.stat().st_size
        report["sizes"] = sizes
        print(f"archive: fullZip={archive_bytes} runtimeZip={sizes['runtimeZipBytes']} appOnlyZip={sizes['appOnlyUpdateZipBytes']} extractedRuntime={sizes['extractedRuntimeBytes']}", flush=True)

        home = temp_base / "home"
        temp_dir = temp_base / "tmp"
        agent_dir = temp_base / "agent"
        cwd = temp_base / "工作 目录"
        sentinel = temp_base / "sentinel"
        for path in (home, temp_dir, cwd):
            path.mkdir(parents=True, exist_ok=True)
        write_fixture(agent_dir)
        report["sentinelFiles"] = make_sentinel_dir(sentinel)
        report["childPath"] = "sentinel-only"

        first = run_once(
            extracted_runtime, manifest, 1, "first", args.idle_seconds, args.timeout,
            cwd, home, temp_dir, agent_dir, sentinel,
        )
        report["runs"].append(first)
        print(
            f"run 1/first: state={first['spawnToStateResponseMs']}ms models={first['spawnToModelsResponseMs']}ms "
            f"idle={first['idleSeconds']}s readyPrivate={first['memoryReady']['privateBytes']} "
            f"idlePrivate={first['memoryAfterIdle']['privateBytes']} shutdown={first['shutdownMs']}ms",
            flush=True,
        )
        for idx in range(2, args.runs + 1):
            run = run_once(
                extracted_runtime, manifest, idx, "restart", 0.0, args.timeout,
                cwd, home, temp_dir, agent_dir, sentinel,
            )
            report["runs"].append(run)
            print(f"run {idx}/restart: state={run['spawnToStateResponseMs']}ms models={run['spawnToModelsResponseMs']}ms", flush=True)

        starts = [run["spawnToStateResponseMs"] for run in report["runs"][1:]]
        model_starts = [run["spawnToModelsResponseMs"] for run in report["runs"][1:]]
        report["summary"] = {
            "firstRunSpawnToStateMs": first["spawnToStateResponseMs"],
            "firstRunSpawnToModelsMs": first["spawnToModelsResponseMs"],
            "restartSpawnToStateMs": median_max(starts),
            "restartSpawnToModelsMs": median_max(model_starts),
            "allRunsPassed": all(run.get("extensionLoaded") for run in report["runs"]),
        }
        report["passed"] = True
        print(f"PASS all {len(report['runs'])} runs; restart spawn->models median={report['summary']['restartSpawnToModelsMs']['median']}ms max={report['summary']['restartSpawnToModelsMs']['max']}ms", flush=True)
        return_code = 0
    except (ProbeFailure, ValueError, OSError) as exc:
        report["failure"] = str(exc)
        report["passed"] = False
        print(f"FAIL {exc}", file=sys.stderr)
        return_code = 1
    finally:
        shutil.rmtree(temp_base, ignore_errors=True)
        report["tempRemoved"] = not temp_base.exists()
        if args.report:
            args.report.parent.mkdir(parents=True, exist_ok=True)
            args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        print(f"tempRemoved={report['tempRemoved']}", flush=True)
    return return_code


if __name__ == "__main__":
    raise SystemExit(main())
