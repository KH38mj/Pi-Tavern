#!/usr/bin/env python3
"""Run the four built-in theme _test.js files against a fresh ptdev Lab.

Each built-in source is read from its fixed repository path and evaluated on a
real page in an isolated Lab profile after creating a synthetic 48-floor story.
The CLI never accepts a script path or JavaScript text. Output is one redacted
JSON document. Example:

  python scripts/test-ui-builtins.py
  python scripts/test-ui-builtins.py --binary dist/pt-dev.exe --desktop
"""
import argparse
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))
from ptdev import fixtures  # noqa: E402
from ptdev.cdp import redact  # noqa: E402
from ptdev.lab import Lab  # noqa: E402

THEMES = ("cassette", "crimson", "scenes", "sky")
BUILTIN_PATHS = {
    theme: ROOT / "internal" / "webui" / "static" / theme / "_test.js"
    for theme in THEMES
}
STORY_FLOORS = 48


def build_binary():
    tmp = tempfile.mkdtemp(prefix="ptbuiltins-build-")
    out = Path(tmp) / "pi-tavern-builtins.exe"
    env = dict(os.environ, CGO_ENABLED="0")
    proc = subprocess.run(
        ["go", "build", "-trimpath", "-o", str(out), "./cmd/pi-tavern"],
        cwd=str(ROOT), env=env, capture_output=True, text=True,
    )
    if proc.returncode != 0:
        shutil.rmtree(tmp, ignore_errors=True)
        raise RuntimeError("go build failed: " + redact((proc.stderr or proc.stdout)[-800:]))
    return out, tmp


def create_story(lab, theme):
    """Create one isolated synthetic multi-floor scratch story through the host API."""
    tag = uuid.uuid4().hex[:8]
    title = f"qa-builtin-{theme}-{tag}"
    marker = f"QA_BUILTIN_{theme.upper()}_{tag}"
    data = lab.api("sessions", {"cardId": "__scratch__", "title": title, "ephemeral": False})
    session = data.get("session") or data
    session_id = session.get("id")
    if not session_id:
        raise AssertionError("fixture session was not created")
    for index in range(STORY_FLOORS):
        role = "assistant" if index % 2 else "user"
        content = (
            marker + " synthetic latest floor"
            if index == STORY_FLOORS - 1
            else f"Synthetic multi-floor story filler {index}"
        )
        lab.api("sessions/turn", {
            "sessionId": session_id,
            "role": role,
            "content": content,
        })
    return {
        "name": "builtin",
        "sessionId": session_id,
        "title": title,
        "marker": marker,
        "turnCount": STORY_FLOORS,
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="fresh pi-tavern executable")
    parser.add_argument("--desktop", action="store_true", help="drive the desktop WebView instead of headless Edge")
    args = parser.parse_args()
    cases = []
    build_dir = None
    try:
        sources = {}
        for theme in THEMES:
            path = BUILTIN_PATHS[theme]
            if not path.is_file():
                raise RuntimeError(f"missing built-in test: internal/webui/static/{theme}/_test.js")
            sources[theme] = path.read_text(encoding="utf-8")
        if args.binary:
            binary = Path(args.binary).resolve()
            if not binary.is_file():
                raise RuntimeError("--binary not found")
        else:
            binary, build_dir = build_binary()
        sha = hashlib.sha256(binary.read_bytes()).hexdigest()[:12]
        for theme in THEMES:
            try:
                with Lab(str(binary), desktop=args.desktop) as lab:
                    fixture = create_story(lab, theme)
                    fixtures.open_fixture(lab.browser, fixture)
                    result = lab.browser.js(sources[theme])
                    if not isinstance(result, str) or not result.startswith("PASS "):
                        raise AssertionError("built-in test returned an unexpected result")
                    cases.append({"theme": theme, "ok": True, "result": redact(result)})
            except Exception as exc:
                cases.append({"theme": theme, "ok": False, "error": redact(str(exc))})
        result = {
            "ok": all(case["ok"] for case in cases),
            "suite": "UI built-ins",
            "mode": "desktop" if args.desktop else "headless-edge",
            "binary": {"provided": bool(args.binary), "sha256": sha},
            "story": {"floors": STORY_FLOORS},
            "sources": [f"internal/webui/static/{theme}/_test.js" for theme in THEMES],
            "cases": cases,
            "failures": [{"theme": c["theme"], "detail": c["error"]} for c in cases if not c["ok"]],
        }
        print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
        return 0 if result["ok"] else 1
    except Exception as exc:
        print(json.dumps({"ok": False, "suite": "UI built-ins", "error": redact(str(exc))},
                         ensure_ascii=False, separators=(",", ":")))
        return 1
    finally:
        if build_dir:
            shutil.rmtree(build_dir, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main())
