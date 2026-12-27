#!/usr/bin/env python3
"""W9-5 isolated loopback budget-caps & atomic pre-send reservation verification runner.

Runs with 0 external model requests and 0 cost budget:
  - Verifies normal production binary builds cleanly (CGO_ENABLED=0) with W9-5 inactive.
  - Verifies HTTP API contract has 0 drift (scripts/check_http_api.py).
  - Runs W9-5 Go loopback tests under default build, -tags w9eval, and -race
    covering Direct HTTP (4-step Responses cap=4/5, native Chat 4, multi-dim caps,
    unknown price/bound/settlement, concurrent race, cancel/revocation/no usage rollback)
    and Pi RPC bridge_ext + handleBudget pre-send gate (continuation + retry boundaries).
  - When --runtime is provided, also runs the real bundled Pi continuation cap test;
    otherwise marks real bundled Pi explicitly as unverified (never faked).
  - Strips all local paths and usernames from the emitted JSON summary.
"""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent

_WIN_DRIVE_PATH_RE = re.compile(r"[A-Za-z]:[\\/][^\s'\"<>|]+")
_WIN_UNC_PATH_RE = re.compile(r"\\\\[^\s'\"<>|]+")
_UNIX_ABS_PATH_RE = re.compile(
    r"(?<![A-Za-z0-9_:])/(?:Users|home|tmp|var|etc|opt|mnt|app|root|private|proc|sys|dev|usr|Library)(?:/[^\s'\"<>|]*)?"
)


def sanitize_text(text: str) -> str:
    out = str(text or "")
    try:
        home_str = str(Path.home())
        if home_str and len(home_str) > 1:
            out = out.replace(home_str, "<redacted_home>")
    except Exception:
        pass
    out = out.replace(str(ROOT), "<repo_root>")
    for env_key in ("USERPROFILE", "HOME", "LOCALAPPDATA", "APPDATA", "TEMP", "TMP"):
        val = os.environ.get(env_key, "")
        if val and len(val) > 3:
            out = out.replace(val, f"<redacted_{env_key.lower()}>")
    out = _WIN_UNC_PATH_RE.sub("<redacted_unc_path>", out)
    out = _WIN_DRIVE_PATH_RE.sub("<redacted_win_path>", out)
    out = _UNIX_ABS_PATH_RE.sub("<redacted_unix_path>", out)
    for user_key in ("USERNAME", "USER"):
        uname = os.environ.get(user_key, "")
        if uname and len(uname) >= 2:
            out = re.sub(rf"\b{re.escape(uname)}\b", "<redacted_user>", out)
    return out


def run_step(cmd: list[str], *, env_extra: dict[str, str] | None = None) -> dict:
    env = os.environ.copy()
    if env_extra:
        env.update(env_extra)
    proc = subprocess.run(
        cmd,
        cwd=str(ROOT),
        env=env,
        capture_output=True,
        text=True,
    )
    tail_lines = (proc.stdout + "\n" + proc.stderr).strip().splitlines()[-12:]
    return {
        "ok": proc.returncode == 0,
        "exit_code": proc.returncode,
        "sanitized_tail": [sanitize_text(line) for line in tail_lines],
    }


def main() -> int:
    parser = argparse.ArgumentParser(description="W9-5 isolated budget-caps verification runner")
    parser.add_argument("--runtime", default="", help="Optional isolated bundled Pi runtime directory")
    parser.add_argument("--report", default="", help="Optional path to write sanitized JSON report")
    args = parser.parse_args()

    results: dict[str, dict] = {}
    all_ok = True

    with tempfile.TemporaryDirectory(prefix="w9-budget-verify-") as tmpdir:
        bin_path = os.path.join(tmpdir, "pi-tavern-normal")
        results["normal_binary_build"] = run_step(
            ["go", "build", "-trimpath", "-o", bin_path, "./cmd/pi-tavern"],
            env_extra={"CGO_ENABLED": "0"},
        )
        all_ok = all_ok and results["normal_binary_build"]["ok"]

    results["http_api_contract"] = run_step([sys.executable, "scripts/check_http_api.py"])
    all_ok = all_ok and results["http_api_contract"]["ok"]

    results["direct_w95_default_test"] = run_step(
        ["go", "test", "-count=1", "./internal/agent", "-run", "TestW9Budget"],
        env_extra={"CGO_ENABLED": "0", "PI_TAVERN_PI_RUNTIME": ""},
    )
    all_ok = all_ok and results["direct_w95_default_test"]["ok"]

    results["direct_w95_w9eval_tag_test"] = run_step(
        ["go", "test", "-tags", "w9eval", "-count=1", "./internal/agent", "-run", "TestW9Budget"],
        env_extra={"CGO_ENABLED": "0", "PI_TAVERN_PI_RUNTIME": ""},
    )
    all_ok = all_ok and results["direct_w95_w9eval_tag_test"]["ok"]

    results["unified_w9eval_integration_test"] = run_step(
        ["go", "test", "-tags", "w9eval", "-count=1", "./internal/webui", "./internal/agent", "-run", "TestW9Eval|TestW9UnifiedEval"],
        env_extra={"CGO_ENABLED": "0", "PI_TAVERN_PI_RUNTIME": ""},
    )
    all_ok = all_ok and results["unified_w9eval_integration_test"]["ok"]

    results["pirpc_bridge_presend_gate_test"] = run_step(
        ["go", "test", "-tags", "w9eval", "-count=1", "./internal/pirpc", "-run", "TestW9Budget"],
        env_extra={"CGO_ENABLED": "0"},
    )
    all_ok = all_ok and results["pirpc_bridge_presend_gate_test"]["ok"]

    results["race_concurrency_direct_and_pirpc"] = run_step(
        ["go", "test", "-race", "-tags", "w9eval", "-count=1", "./internal/agent", "./internal/pirpc", "./internal/webui", "-run", "TestW9Budget|TestW9EvalHTTPBudget"],
        env_extra={"PI_TAVERN_PI_RUNTIME": ""},
    )
    all_ok = all_ok and results["race_concurrency_direct_and_pirpc"]["ok"]

    runtime_dir = args.runtime.strip() or os.environ.get("PI_TAVERN_PI_RUNTIME", "").strip()
    if runtime_dir:
        results["bundled_pi_runtime_e2e"] = run_step(
            ["go", "test", "-tags", "w9eval", "-count=1", "./internal/agent", "./internal/webui", "-run", "TestW9BudgetBundledPiContinuationBoundary|TestW9EvalHTTPBudgetBundledPiEndToEnd"],
            env_extra={"CGO_ENABLED": "0", "PI_TAVERN_PI_RUNTIME": runtime_dir},
        )
        all_ok = all_ok and results["bundled_pi_runtime_e2e"]["ok"]
    else:
        results["bundled_pi_runtime_e2e"] = {
            "status": "unverified",
            "reason": "bundled_pi_runtime_not_provided_in_sandbox",
        }

    report = {
        "task": "W9-5",
        "external_model_requests": 0,
        "external_cost_usd": 0,
        "billing_boundary": "synthetic_loopback_zero_external_cost",
        "ok": all_ok,
        "checks": results,
    }
    payload = json.dumps(report, indent=2, ensure_ascii=False)
    if args.report:
        Path(args.report).write_text(payload + "\n", encoding="utf-8")
    print(payload)
    return 0 if all_ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
