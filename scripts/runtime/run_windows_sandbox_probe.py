"""Run the B0 runtime probe inside Windows Sandbox (clean Windows, networking disabled)."""

from __future__ import annotations

import argparse
import json
import shutil
import subprocess
import sys
import time
import zipfile
from pathlib import Path
from xml.sax.saxutils import escape

from runtime_common import sha256_file, verify_runtime

ROOT = Path(__file__).resolve().parents[2]
WSB_EXE = Path(r"C:\Windows\System32\WindowsSandbox.exe")
SCRIPT_NAME = "windows_sandbox_probe.ps1"


def build_archive(runtime: Path, archive: Path) -> None:
    archive.parent.mkdir(parents=True, exist_ok=True)
    with zipfile.ZipFile(archive, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
        for path in sorted(runtime.rglob("*"), key=lambda p: p.as_posix()):
            if path.is_file():
                zf.write(path, "runtime/" + path.relative_to(runtime).as_posix())


def make_wsb(input_dir: Path, output_dir: Path, wsb_path: Path) -> None:
    config = f"""<Configuration>
  <Networking>Disable</Networking>
  <MappedFolders>
    <MappedFolder>
      <HostFolder>{escape(str(input_dir.resolve()))}</HostFolder>
      <ReadOnly>true</ReadOnly>
    </MappedFolder>
    <MappedFolder>
      <HostFolder>{escape(str(output_dir.resolve()))}</HostFolder>
      <ReadOnly>false</ReadOnly>
    </MappedFolder>
  </MappedFolders>
  <LogonCommand>
    <Command>powershell.exe -NoProfile -ExecutionPolicy Bypass -File C:\\Users\\WDAGUtilityAccount\\Desktop\\input\\{SCRIPT_NAME}</Command>
  </LogonCommand>
</Configuration>
"""
    wsb_path.write_text(config, encoding="utf-8")


def wait_for_done(done_file: Path, report_file: Path, timeout: float, progress_file: Path) -> bool:
    started = time.time()
    seen = 0
    while time.time() - started < timeout:
        if done_file.exists() and report_file.exists():
            return True
        if progress_file.exists():
            try:
                lines = progress_file.read_text(encoding="utf-8-sig", errors="replace").splitlines()
                while seen < len(lines):
                    print("sandbox:", lines[seen].lstrip("﻿"), flush=True)
                    seen += 1
            except OSError:
                pass
        time.sleep(1)
    return done_file.exists() and report_file.exists()


def main() -> int:
    if hasattr(sys.stdout, "reconfigure"):
        sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--runtime", type=Path, default=ROOT / "dist/runtime/windows-x64/pi-1.3.0-node-22.21.0")
    parser.add_argument("--runs", type=int, default=5)
    parser.add_argument("--idle-seconds", type=int, default=60)
    parser.add_argument("--timeout-seconds", type=int, default=30)
    parser.add_argument("--wait-seconds", type=int, default=420)
    parser.add_argument("--work-dir", type=Path, default=ROOT / "dist/sandbox-probe")
    args = parser.parse_args()

    if not WSB_EXE.is_file():
        print(f"Windows Sandbox is not available: {WSB_EXE} missing", file=sys.stderr)
        return 2
    runtime = args.runtime.resolve()
    manifest = verify_runtime(runtime)
    work = args.work_dir.resolve()
    input_dir = work / "input"
    output_dir = work / "output"
    if work.exists():
        shutil.rmtree(work)
    input_dir.mkdir(parents=True)
    output_dir.mkdir(parents=True)

    archive = input_dir / "runtime.zip"
    print("packing runtime archive...", flush=True)
    build_archive(runtime, archive)
    zip_sha = sha256_file(archive)
    shutil.copy2(Path(__file__).with_name(SCRIPT_NAME), input_dir / SCRIPT_NAME)
    meta = {
        "zipSha256": zip_sha,
        "runs": args.runs,
        "idleSeconds": args.idle_seconds,
        "timeoutSeconds": args.timeout_seconds,
        "manifestSha256": sha256_file(runtime / "manifest.json"),
        "manifestNodeSha256": manifest["node"]["sha256"],
        "manifestPiSha256": manifest["pi"]["sha256"],
        "expectedExtensionRelative": manifest["trustedExtensions"][0]["path"],
        "expectedExtensionSha256": manifest["trustedExtensions"][0]["sha256"],
    }
    (input_dir / "input-meta.json").write_text(json.dumps(meta, indent=2), encoding="utf-8")
    wsb_path = work / "probe.wsb"
    make_wsb(input_dir, output_dir, wsb_path)

    started = time.time()
    subprocess.Popen([str(WSB_EXE), str(wsb_path)], cwd=str(work))
    done_file = output_dir / "sandbox-done.txt"
    report_file = output_dir / "sandbox-report.json"
    ok = wait_for_done(done_file, report_file, args.wait_seconds, output_dir / "progress.txt")
    # Give the in-sandbox shutdown a moment to tear down the VM.
    time.sleep(4)
    if not ok:
        print("sandbox probe timed out; stopping Windows Sandbox window", file=sys.stderr)
        subprocess.run(
            [
                "powershell", "-NoProfile", "-NonInteractive", "-Command",
                "Get-Process WindowsSandboxRemoteSession -ErrorAction SilentlyContinue | "
                "Where-Object { $_.MainWindowTitle -eq 'Windows Sandbox' } | Stop-Process -Force",
            ],
            check=False,
        )
        return 1
    report = json.loads(report_file.read_text(encoding="utf-8-sig"))
    print(f"sandbox elapsed: {time.time() - started:.1f}s", flush=True)
    print(json.dumps({
        "passed": report.get("passed"),
        "error": report.get("error"),
        "sandbox": report.get("sandbox"),
        "archive": report.get("archive"),
        "runs": [
            {k: r.get(k) for k in (
                "runIndex", "kind", "spawnToStateResponseMs", "spawnToModelsResponseMs",
                "spawnToCommandsResponseMs", "stateModel", "extensionLoaded",
                "usesBundledNode", "usesBundledCli", "memoryReady", "memoryAfterIdle",
                "shutdownMs", "exitCode", "forcedKill", "lingeringProcesses", "stderrBytes",
            )}
            for r in report.get("runs", [])
        ],
    }, ensure_ascii=False, indent=2), flush=True)
    return 0 if report.get("passed") is True else 1


if __name__ == "__main__":
    raise SystemExit(main())
