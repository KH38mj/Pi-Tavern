#!/usr/bin/env python3
"""Playwright regression test for 3 P0/P1 WebUI bugfixes:
  (a) P0: #scriptHostFrame color-scheme matches active WebUI theme under prefers-color-scheme: light
      (no whiteout in dark theme, clean dark -> light -> dark transitions).
  (b) P1: Variable Audit Ledger .vars-ledger-rollback displays '撤销此步（回到变更前）' without raw JS
      source and triggers POST /api/sessions/vars/rollback cleanly.
  (c) P1: Curly-quoted dialogue inside .msg-prose q suppresses UA quote pseudo-elements in dark & light themes.
"""
import argparse
import json
import os
import socket
import struct
import subprocess
import tempfile
import time
import urllib.request
import zlib
from pathlib import Path

from playwright.sync_api import sync_playwright

OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
CARD_NAME = "WebUI 回归测试卡"
ROLLBACK_LABEL = "撤销此步（回到变更前）"


def find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def api(base_url: str, path: str, payload=None):
    url = f"{base_url}/api/{path}"
    data = None
    headers = {}
    if payload is not None:
        data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers)
    with OPENER.open(req, timeout=15) as resp:
        return json.loads(resp.read().decode("utf-8"))


def wait_for_server(base_url: str, timeout: float = 15.0) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            api(base_url, "cards")
            return
        except Exception:
            time.sleep(0.15)
    raise RuntimeError(f"Server at {base_url} did not become ready within {timeout}s")


def png_region_mean_luminance(png_bytes: bytes, x0: int, y0: int, x1: int, y1: int) -> float:
    """Decode an 8-bit RGB/RGBA PNG without third-party imaging deps and return mean luminance in [x0:x1, y0:y1]."""
    assert png_bytes[:8] == b"\x89PNG\r\n\x1a\n", "not a PNG"
    pos = 8
    width = height = bit_depth = color_type = 0
    idat_parts = []
    while pos < len(png_bytes):
        length, ctype = struct.unpack(">I4s", png_bytes[pos : pos + 8])
        chunk = png_bytes[pos + 8 : pos + 8 + length]
        pos += 12 + length
        if ctype == b"IHDR":
            width, height, bit_depth, color_type, _, _, _ = struct.unpack(">IIBBBBB", chunk)
        elif ctype == b"IDAT":
            idat_parts.append(chunk)
        elif ctype == b"IEND":
            break
    assert bit_depth == 8 and color_type in (2, 6), f"unsupported PNG format: depth={bit_depth} type={color_type}"
    bpp = 3 if color_type == 2 else 4
    raw = zlib.decompress(b"".join(idat_parts))
    stride = width * bpp
    rows = []
    prev = bytearray(stride)
    idx = 0
    for _ in range(height):
        ftype = raw[idx]
        idx += 1
        row = bytearray(raw[idx : idx + stride])
        idx += stride
        if ftype == 1:  # Sub
            for i in range(bpp, stride):
                row[i] = (row[i] + row[i - bpp]) & 0xFF
        elif ftype == 2:  # Up
            for i in range(stride):
                row[i] = (row[i] + prev[i]) & 0xFF
        elif ftype == 3:  # Average
            for i in range(stride):
                left = row[i - bpp] if i >= bpp else 0
                row[i] = (row[i] + ((left + prev[i]) >> 1)) & 0xFF
        elif ftype == 4:  # Paeth
            for i in range(stride):
                a = row[i - bpp] if i >= bpp else 0
                b = prev[i]
                c = prev[i - bpp] if i >= bpp else 0
                p = a + b - c
                pa, pb, pc = abs(p - a), abs(p - b), abs(p - c)
                pr = a if (pa <= pb and pa <= pc) else (b if pb <= pc else c)
                row[i] = (row[i] + pr) & 0xFF
        rows.append(row)
        prev = row

    x0, y0 = max(0, x0), max(0, y0)
    x1, y1 = min(width, x1), min(height, y1)
    total = 0.0
    count = 0
    for y in range(y0, y1, 2):
        row = rows[y]
        for x in range(x0, x1, 2):
            off = x * bpp
            r, g, b = row[off], row[off + 1], row[off + 2]
            total += 0.2126 * r + 0.7152 * g + 0.0722 * b
            count += 1
    assert count > 0, "empty pixel sample region"
    return total / count


def setup_fixture(base_url: str, data_dir: Path) -> tuple[str, str]:
    cards_dir = data_dir / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    card = {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": CARD_NAME,
            "description": "合成测试角色，用于验证脚本宿主主题同步、变量账本回滚按钮与对话引号样式。",
            "first_mes": '她轻轻推开木门，低声说道：“月色真美，今夜适合整理账本。”\n\n随后又补充了一句："Welcome back."',
            "creator": "ptdev",
            "extensions": {
                "tavern_helper": {
                    "scripts": [
                        {
                            "type": "script",
                            "id": "th-theme-sync-probe",
                            "name": "Theme Sync Probe",
                            "enabled": True,
                            "content": "window.__ptThemeProbeReady = true;",
                            "button": {"enabled": False, "buttons": []},
                        }
                    ],
                    "variables": {"hp": 100},
                }
            },
        },
    }
    (cards_dir / "webui-regression-card.json").write_text(
        json.dumps(card, ensure_ascii=False), encoding="utf-8"
    )
    api(base_url, "cards/scan", {"dir": str(cards_dir)})
    cards = api(base_url, "cards").get("cards", [])
    found = next((c for c in cards if c.get("name") == CARD_NAME), None)
    if not found:
        raise RuntimeError("synthetic card not found after scan")

    created = api(
        base_url,
        "sessions",
        {"cardId": found["id"], "title": "WebUI 回归会话", "greetingIndex": 0, "ephemeral": False},
    )
    session_id = created["session"]["id"]

    # Seed initial vars and a second update so Variable Audit Ledger records a diff event.
    api(base_url, "sessions/vars", {"sessionId": session_id, "varsJson": json.dumps({"hp": 100}), "source": "manual"})
    api(
        base_url,
        "sessions/vars",
        {"sessionId": session_id, "varsJson": json.dumps({"hp": 42, "status": "poisoned"}), "source": "manual"},
    )
    return found["id"], session_id


def check_script_host_scheme(page, expected: str) -> None:
    handle = page.locator("#scriptHostFrame").element_handle(timeout=8000)
    assert handle is not None, "#scriptHostFrame element missing"
    frame = handle.content_frame()
    assert frame is not None, "#scriptHostFrame content_frame unavailable"
    frame.wait_for_function(
        """(exp) => {
            const meta = document.querySelector('meta[name="color-scheme"]');
            const cs = getComputedStyle(document.documentElement).colorScheme;
            return meta && meta.getAttribute('content') === exp && cs === exp;
        }""",
        arg=expected,
        timeout=8000,
    )


def check_quotes(page, theme_label: str) -> None:
    info = page.evaluate(
        """() => {
            const qs = Array.from(document.querySelectorAll('.msg-prose q'));
            return qs.map(q => ({
                text: q.textContent,
                quotes: getComputedStyle(q).quotes,
                before: getComputedStyle(q, '::before').content,
                after: getComputedStyle(q, '::after').content,
            }));
        }"""
    )
    assert len(info) >= 2, f"[{theme_label}] expected at least 2 <q> elements, got {info}"
    curly = next((item for item in info if "月色真美" in item["text"]), None)
    assert curly is not None, f"[{theme_label}] curly-quoted dialogue <q> missing: {info}"
    assert curly["text"].count("“") == 1 and curly["text"].count("”") == 1, f"[{theme_label}] unexpected quote count: {curly}"
    for item in info:
        assert item["quotes"] == "none", f"[{theme_label}] expected quotes: none, got {item}"
        assert item["before"] == "none", f"[{theme_label}] expected ::before content: none, got {item}"
        assert item["after"] == "none", f"[{theme_label}] expected ::after content: none, got {item}"


def run(args) -> None:
    binary = Path(args.binary).resolve()
    assert binary.is_file(), f"binary not found: {binary}"
    shots_dir = Path(args.shots).resolve() if args.shots else None
    if shots_dir:
        shots_dir.mkdir(parents=True, exist_ok=True)

    port = find_free_port()
    base_url = f"http://127.0.0.1:{port}"

    with tempfile.TemporaryDirectory(prefix="pi-tavern-webui-reg-") as tmp:
        data_dir = Path(tmp) / "data"
        proc = subprocess.Popen(
            [str(binary), "--data-dir", str(data_dir), "--web", f"127.0.0.1:{port}"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env={**os.environ, "NO_PROXY": "127.0.0.1,localhost"},
        )
        try:
            wait_for_server(base_url)
            _, session_id = setup_fixture(base_url, data_dir)

            with sync_playwright() as pw:
                browser = pw.chromium.launch(
                    headless=True,
                    args=["--no-sandbox", "--disable-gpu"],
                )
                # Emulate prefers-color-scheme: light to reproduce the P0 dark-theme whiteout condition.
                context = browser.new_context(
                    viewport={"width": 1280, "height": 800},
                    color_scheme="light",
                )
                page = context.new_page()
                console_errors = []
                page.on("pageerror", lambda err: console_errors.append(str(err)))

                page.goto(base_url, wait_until="domcontentloaded")
                page.wait_for_selector(".thread-title", timeout=10000)
                page.locator(".thread-title", has_text="WebUI 回归会话").first.click()
                page.wait_for_selector(".msg-prose q", timeout=10000)

                # --- (a) P0: Dark theme under prefers-color-scheme: light ---
                assert page.locator("#appShell").get_attribute("data-theme") == "dark"
                srcdoc = page.locator("#scriptHostFrame").get_attribute("srcdoc") or ""
                assert '<meta name="color-scheme" content="dark">' in srcdoc, "srcdoc missing dark meta color-scheme"
                assert "color-scheme:dark;" in srcdoc, "srcdoc missing dark html color-scheme"
                check_script_host_scheme(page, "dark")

                # Verify dark story viewport pixels (no whiteout).
                dark_shot = page.screenshot()
                if shots_dir:
                    (shots_dir / "01-dark-theme-script-host.png").write_bytes(dark_shot)
                dark_lum = png_region_mean_luminance(dark_shot, 360, 140, 920, 620)
                assert dark_lum < 70, f"dark theme appears washed out / whiteout (mean luminance={dark_lum:.1f})"

                # --- (c) P1: Dialogue quotes in dark theme ---
                check_quotes(page, "dark")

                # Toggle dark -> light -> dark
                page.locator("#btnThemeToggle").click()
                page.wait_for_function("() => document.getElementById('appShell').dataset.theme === 'light'", timeout=5000)
                check_script_host_scheme(page, "light")
                light_shot = page.screenshot()
                if shots_dir:
                    (shots_dir / "02-light-theme-script-host.png").write_bytes(light_shot)
                light_lum = png_region_mean_luminance(light_shot, 360, 140, 920, 620)
                assert light_lum > 180, f"light theme did not render light canvas (mean luminance={light_lum:.1f})"
                check_quotes(page, "light")

                page.locator("#btnThemeToggle").click()
                page.wait_for_function("() => document.getElementById('appShell').dataset.theme === 'dark'", timeout=5000)
                check_script_host_scheme(page, "dark")
                dark_again_shot = page.screenshot()
                dark_again_lum = png_region_mean_luminance(dark_again_shot, 360, 140, 920, 620)
                assert dark_again_lum < 70, f"dark theme after toggle regressed to whiteout (mean luminance={dark_again_lum:.1f})"

                # --- (b) P1: Variable Audit Ledger rollback button ---
                if "right-collapsed" in (page.locator("#appShell").get_attribute("class") or ""):
                    page.locator("#btnToggleRight").click()
                page.locator("#tabDiff").click()
                rollback_btn = page.locator(".vars-ledger-rollback").first
                rollback_btn.wait_for(state="visible", timeout=8000)
                btn_text = (rollback_btn.text_content() or "").strip()
                assert btn_text == ROLLBACK_LABEL, f"unexpected rollback button label: {btn_text!r}"
                assert "async" not in btn_text and "=>" not in btn_text, f"raw JS leaked into button: {btn_text!r}"

                if shots_dir:
                    (shots_dir / "03-vars-ledger-rollback.png").write_bytes(page.screenshot())

                with page.expect_response(
                    lambda resp: resp.url.endswith("/api/sessions/vars/rollback") and resp.request.method == "POST",
                    timeout=8000,
                ) as resp_info:
                    rollback_btn.click()
                assert resp_info.value.status == 200, f"rollback API returned {resp_info.value.status}"
                rollback_body = resp_info.value.json()
                reverted_vars = json.loads(rollback_body["varsJson"])
                assert reverted_vars == {"hp": 100}, f"expected vars reverted to hp=100, got {reverted_vars}"

                assert not console_errors, f"unexpected page errors: {console_errors}"
                browser.close()

            print(
                json.dumps(
                    {
                        "ok": True,
                        "darkLuminance": round(dark_lum, 1),
                        "lightLuminance": round(light_lum, 1),
                        "darkAgainLuminance": round(dark_again_lum, 1),
                        "rollbackLabel": btn_text,
                        "revertedVars": reverted_vars,
                        "quotesVerified": ["dark", "light"],
                    },
                    ensure_ascii=False,
                )
            )
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", required=True, help="Path to built pi-tavern binary")
    parser.add_argument("--shots", default="", help="Optional directory to save verification PNGs")
    run(parser.parse_args())
