#!/usr/bin/env python3
"""Dual-end negative regression tests for PR #21:
1. Pre-delta stream retry snapshot isolation, composer draft preservation, and
   live authorization validation (no-image->image, image A->image B, same text
   different attachments, removed attachments + consecutive failures, model &
   thinkingLevel preservation, session switch, and desktop WebView2 catchup
   authorization revocation).
2. Per-card world_rules.json sidecar editor dirty-draft protection across mode
   switch, export refresh, late async load, validation failure, card switching,
   and explicit confirmation before discarding unsaved edits.

Runs against a freshly built pi-tavern binary with an isolated --data-dir and a
synthetic OpenAI-compatible upstream server. No real credentials or network calls.
"""
import argparse
import base64
import json
import os
import shutil
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
import urllib.request
import zlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from playwright.sync_api import sync_playwright

ROOT = Path(__file__).resolve().parents[1]


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def make_png(r: int, g: int, b: int) -> bytes:
    """Create a valid minimal 2x2 RGBA PNG of a distinct solid color."""
    w, h = 2, 2
    raw = b"".join(b"\x00" + bytes([r, g, b, 255]) * w for _ in range(h))

    def chunk(tag: bytes, data: bytes) -> bytes:
        crc = zlib.crc32(tag + data) & 0xFFFFFFFF
        return struct.pack(">I", len(data)) + tag + data + struct.pack(">I", crc)

    ihdr = struct.pack(">IIBBBBB", w, h, 8, 6, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", ihdr)
        + chunk(b"IDAT", zlib.compress(raw))
        + chunk(b"IEND", b"")
    )


def make_card_json(name: str, greeting: str) -> bytes:
    card = {
        "spec": "chara_card_v2",
        "spec_version": "2.0",
        "data": {
            "name": name,
            "description": f"Synthetic test card {name}",
            "personality": "calm",
            "scenario": "regression test",
            "first_mes": greeting,
            "mes_example": "",
            "character_book": {
                "name": f"{name} Lore",
                "entries": [
                    {
                        "uid": 1,
                        "keys": ["alpha"],
                        "content": f"Lore entry for {name}",
                        "enabled": True,
                        "constant": False,
                    }
                ],
            },
        },
    }
    return json.dumps(card, ensure_ascii=False).encode("utf-8")


class SyntheticUpstream:
    """OpenAI-compatible /v1/chat/completions mock with programmable responses."""

    def __init__(self):
        self.queue = []
        self.requests = []
        self.lock = threading.Lock()
        self.port = free_port()
        parent = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, fmt, *args):
                pass

            def do_GET(self):
                if self.path.endswith("/models"):
                    body = json.dumps(
                        {"data": [{"id": "synth-model-a"}, {"id": "synth-model-b"}]}
                    ).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(404)
                self.end_headers()

            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length)
                try:
                    payload = json.loads(raw.decode("utf-8"))
                except Exception:
                    payload = {"_raw": raw.decode("utf-8", errors="replace")}

                with parent.lock:
                    parent.requests.append(payload)
                    action = parent.queue.pop(0) if parent.queue else {"status": 200, "text": "SYNTH_OK"}

                status = action.get("status", 200)
                if status != 200:
                    err_body = json.dumps(
                        {"error": {"message": action.get("error", f"synthetic upstream HTTP {status}")}}
                    ).encode("utf-8")
                    self.send_response(status)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(err_body)))
                    self.end_headers()
                    self.wfile.write(err_body)
                    return

                reply_text = action.get("text", "SYNTH_OK")
                chunk1 = json.dumps(
                    {
                        "id": "chatcmpl-synth",
                        "object": "chat.completion.chunk",
                        "choices": [{"index": 0, "delta": {"role": "assistant", "content": reply_text}, "finish_reason": None}],
                    }
                )
                chunk2 = json.dumps(
                    {
                        "id": "chatcmpl-synth",
                        "object": "chat.completion.chunk",
                        "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                    }
                )
                sse = f"data: {chunk1}\n\ndata: {chunk2}\n\ndata: [DONE]\n\n".encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Cache-Control", "no-cache")
                self.end_headers()
                self.wfile.write(sse)
                self.wfile.flush()

        self.server = ThreadingHTTPServer(("127.0.0.1", self.port), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    @property
    def base_url(self) -> str:
        return f"http://127.0.0.1:{self.port}/v1"

    def enqueue(self, *actions):
        with self.lock:
            self.queue.extend(actions)

    def clear(self):
        with self.lock:
            self.queue.clear()
            self.requests.clear()

    def close(self):
        self.server.shutdown()
        self.server.server_close()


def api_json(base_url: str, path: str, payload=None, method=None):
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    req = urllib.request.Request(
        f"{base_url}{path}",
        data=data,
        method=method or ("POST" if data is not None else "GET"),
        headers={"Content-Type": "application/json"} if data is not None else {},
    )
    with urllib.request.urlopen(req, timeout=10) as resp:
        return json.loads(resp.read().decode("utf-8"))


def wait_server(base_url: str, timeout: float = 15.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(f"{base_url}/api/health", timeout=2) as r:
                if r.status == 200:
                    return
        except Exception:
            pass
        time.sleep(0.15)
    raise RuntimeError(f"pi-tavern did not become ready at {base_url}")


def attach_synthetic_image(page, name: str, png_bytes: bytes):
    b64 = base64.b64encode(png_bytes).decode("ascii")
    page.evaluate(
        """({ name, b64 }) => {
          const bin = atob(b64);
          const arr = new Uint8Array(bin.length);
          for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i);
          const file = new File([arr], name, { type: 'image/png' });
          const dt = new DataTransfer();
          dt.items.add(file);
          const input = document.getElementById('composerImageInput');
          input.files = dt.files;
          input.dispatchEvent(new Event('change', { bubbles: true }));
        }""",
        {"name": name, "b64": b64},
    )


def select_card_session(page, card_name: str):
    page.locator(f'.project-group:has-text("{card_name}") .thread-item').first.click()
    page.wait_for_timeout(300)


def clear_composer_images(page):
    while page.locator("#composerImagesStrip .composer-img-rm").count() > 0:
        page.locator("#composerImagesStrip .composer-img-rm").first.click()


def composer_state(page):
    return page.evaluate(
        """() => {
          const text = document.getElementById('composerInput')?.value ?? '';
          const strip = document.getElementById('composerImagesStrip');
          const imgs = strip ? [...strip.querySelectorAll('.composer-img-chip img')] : [];
          return {
            text,
            imageCount: imgs.length,
            imageAlts: imgs.map(el => el.getAttribute('alt') || '')
          };
        }"""
    )


def count_in_upstream_payload(payload: dict, text_needle: str, img_b64: str = "") -> tuple[int, int]:
    serialized = json.dumps(payload, ensure_ascii=False)
    t_cnt = serialized.count(text_needle) if text_needle else 0
    i_cnt = serialized.count(img_b64) if img_b64 else 0
    return (t_cnt, i_cnt)


def saved_user_turns_matching(base_url: str, session_id: str, text_needle: str) -> list[dict]:
    detail = api_json(base_url, f"/api/sessions/detail?id={session_id}")
    return [t for t in detail.get("turns", []) if t.get("role") == "user" and t.get("content") == text_needle]


def run_tests(binary: Path, screenshot_dir: Path | None):
    tmp_dir = Path(tempfile.mkdtemp(prefix="pt-retry-sidecar-"))
    upstream = SyntheticUpstream()
    port = free_port()
    base_url = f"http://127.0.0.1:{port}"
    proc = None
    try:
        # Prepare two cards in data-dir/cards so server indexes them on startup.
        cards_dir = tmp_dir / "cards"
        cards_dir.mkdir(parents=True, exist_ok=True)
        (cards_dir / "card_alpha.json").write_bytes(make_card_json("Card Alpha", "Hello from Alpha"))
        (cards_dir / "card_beta.json").write_bytes(make_card_json("Card Beta", "Hello from Beta"))

        proc = subprocess.Popen(
            [str(binary), "-web", f"127.0.0.1:{port}", "-data-dir", str(tmp_dir)],
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            text=True,
        )
        wait_server(base_url)

        # Configure settings to point to synthetic upstream
        cur_settings = api_json(base_url, "/api/settings").get("settings", {})
        cur_settings.update(
            {
                "runtimeMode": "direct",
                "providerType": "openai",
                "baseUrl": upstream.base_url,
                "apiKey": "sk-synthetic-test",
                "defaultModel": "synth-model-a",
                "models": ["synth-model-a", "synth-model-b"],
                "thinkingLevel": "",
                "cardScriptPolicy": "sandboxed",
            }
        )
        api_json(base_url, "/api/settings", cur_settings, method="POST")

        # Find card IDs and create two sessions (Alpha and Beta)
        cards_resp = api_json(base_url, "/api/cards")
        cards = cards_resp.get("cards", [])
        card_a = next(c for c in cards if c.get("name") == "Card Alpha")
        card_b = next(c for c in cards if c.get("name") == "Card Beta")

        sess_a = api_json(base_url, "/api/sessions", {"cardId": card_a["id"]})["session"]
        sess_b = api_json(base_url, "/api/sessions", {"cardId": card_b["id"]})["session"]

        png_a = make_png(220, 40, 40)    # red (A2)
        png_a3 = make_png(210, 50, 40)   # red-orange (A3)
        png_a4 = make_png(230, 30, 50)   # crimson (A4)
        png_a6 = make_png(200, 35, 45)   # dark red (A6)
        png_b = make_png(40, 80, 220)    # blue (live draft)
        b64_a = base64.b64encode(png_a).decode("ascii")
        b64_a3 = base64.b64encode(png_a3).decode("ascii")
        b64_a4 = base64.b64encode(png_a4).decode("ascii")
        b64_a6 = base64.b64encode(png_a6).decode("ascii")
        b64_b = base64.b64encode(png_b).decode("ascii")

        with sync_playwright() as p:
            browser = p.chromium.launch(headless=True)
            context = browser.new_context(viewport={"width": 1280, "height": 800})
            page = context.new_page()

            # Capture outgoing /api/chat/stream request bodies
            stream_reqs = []

            def on_request(req):
                if req.url.endswith("/api/chat/stream") and req.method == "POST":
                    try:
                        stream_reqs.append(json.loads(req.post_data or "{}"))
                    except Exception:
                        stream_reqs.append({})

            page.on("request", on_request)

            page.goto(base_url, wait_until="networkidle")
            page.wait_for_selector("#composerInput")

            # Select Session Alpha explicitly
            select_card_session(page, "Card Alpha")

            # ================================================================
            # SUITE A1: 无图 -> 有图 (Reproduces exact reviewer bug report)
            # ================================================================
            stream_reqs.clear()
            upstream.clear()
            upstream.enqueue(
                {"status": 400, "error": "synthetic-400-plain"},
                {"status": 200, "text": "RETRY_PLAIN_OK"},
            )
            page.fill("#composerInput", "OLD_PLAIN_TEXT")
            page.click("#btnSend")
            page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")

            # Now type a different draft AND attach a synthetic image
            page.fill("#composerInput", "NEW_DRAFT_TEXT")
            attach_synthetic_image(page, "new_draft.png", png_b)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")

            # Click Retry on the previous error card
            page.click("#streamErrorNotice .btn-stream-retry")
            page.wait_for_function("() => document.body.innerText.includes('RETRY_PLAIN_OK')")

            assert len(stream_reqs) == 2, f"expected 2 stream requests, got {len(stream_reqs)}"
            r1, r2 = stream_reqs[0], stream_reqs[1]
            assert r1.get("content") == "OLD_PLAIN_TEXT" and not r1.get("images"), f"A1 req1 mismatch: {r1}"
            assert r2.get("reuseTurnId", 0) > 0 and r2.get("reuseTurnVersion"), f"A1 req2 must reuse landed turn: {r2}"
            assert r2.get("content") == "" and not r2.get("images"), f"A1 req2 must not resend content/images: {r2}"
            assert len(upstream.requests) == 2, f"A1 expected 2 upstream requests, got {len(upstream.requests)}"
            counts_a1 = [count_in_upstream_payload(req, "OLD_PLAIN_TEXT", b64_b) for req in upstream.requests]
            assert counts_a1 == [(1, 0), (1, 0)], f"A1 upstream (old_text, leaked_blue_img) counts mismatch: {counts_a1}"
            saved_a1 = saved_user_turns_matching(base_url, sess_a["id"], "OLD_PLAIN_TEXT")
            assert len(saved_a1) == 1, f"A1 duplicate saved user turns: {len(saved_a1)}"
            draft = composer_state(page)
            assert draft["text"] == "NEW_DRAFT_TEXT", f"draft text mutated: {draft}"
            assert draft["imageCount"] == 1 and draft["imageAlts"] == ["new_draft.png"], f"draft image consumed: {draft}"
            print("PASS A1: plain->image retry reused landed turn (no duplicate), isolated upstream, preserved new draft + image")

            # Clear draft for next test
            page.locator("#composerImagesStrip .composer-img-rm").click()
            page.fill("#composerInput", "")

            # ================================================================
            # SUITE A2: 图 A -> 图 B
            # ================================================================
            stream_reqs.clear()
            upstream.clear()
            upstream.enqueue(
                {"status": 400, "error": "synthetic-400-img-a"},
                {"status": 200, "text": "RETRY_IMG_A_OK"},
            )
            page.fill("#composerInput", "MSG_WITH_A")
            attach_synthetic_image(page, "img_a.png", png_a)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")
            page.click("#btnSend")
            page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")

            # Replace draft with MSG_WITH_B + img_b.png
            clear_composer_images(page)
            page.fill("#composerInput", "MSG_WITH_B")
            attach_synthetic_image(page, "img_b.png", png_b)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")

            page.click("#streamErrorNotice .btn-stream-retry")
            page.wait_for_function("() => document.body.innerText.includes('RETRY_IMG_A_OK')")

            assert len(stream_reqs) == 2
            assert stream_reqs[1].get("reuseTurnId", 0) > 0 and stream_reqs[1].get("content") == "" and not stream_reqs[1].get("images")
            counts_a2 = [count_in_upstream_payload(req, "MSG_WITH_A", b64_a) for req in upstream.requests]
            assert counts_a2 == [(1, 1), (1, 1)], f"A2 upstream (text, red_img) counts mismatch: {counts_a2}"
            leaked_b_a2 = [count_in_upstream_payload(req, "MSG_WITH_B", b64_b) for req in upstream.requests]
            assert leaked_b_a2 == [(0, 0), (0, 0)], f"A2 leaked draft B into upstream: {leaked_b_a2}"
            saved_a2 = saved_user_turns_matching(base_url, sess_a["id"], "MSG_WITH_A")
            assert len(saved_a2) == 1, f"A2 duplicate saved user turns: {len(saved_a2)}"
            draft = composer_state(page)
            assert draft["text"] == "MSG_WITH_B", f"A2 draft text mismatch: {draft}"
            assert draft["imageCount"] == 1 and draft["imageAlts"] == ["img_b.png"], f"A2 draft image mismatch: {draft}"
            print("PASS A2: image A -> image B retry reused landed turn with exact (1,1) upstream counts and preserved draft B")

            # ================================================================
            # SUITE A3: 同文字不同附件 (Same text, different attachment)
            # ================================================================
            page.locator("#composerImagesStrip .composer-img-rm").click()
            stream_reqs.clear()
            upstream.clear()
            upstream.enqueue(
                {"status": 400, "error": "synthetic-400-same-text"},
                {"status": 200, "text": "RETRY_SAME_TEXT_OK"},
            )
            page.fill("#composerInput", "IDENTICAL_TEXT")
            attach_synthetic_image(page, "img_a3.png", png_a3)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")
            page.click("#btnSend")
            page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")

            # Keep SAME text "IDENTICAL_TEXT", swap attachment to img_b.png
            clear_composer_images(page)
            page.fill("#composerInput", "IDENTICAL_TEXT")
            attach_synthetic_image(page, "img_b.png", png_b)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")

            page.click("#streamErrorNotice .btn-stream-retry")
            page.wait_for_function("() => document.body.innerText.includes('RETRY_SAME_TEXT_OK')")

            assert len(stream_reqs) == 2
            assert stream_reqs[1].get("reuseTurnId", 0) > 0 and stream_reqs[1].get("content") == "" and not stream_reqs[1].get("images")
            counts_a3 = [count_in_upstream_payload(req, "IDENTICAL_TEXT", b64_a3) for req in upstream.requests]
            assert counts_a3 == [(1, 1), (1, 1)], f"A3 upstream counts mismatch: {counts_a3}"
            assert all(count_in_upstream_payload(req, "", b64_b)[1] == 0 for req in upstream.requests), "A3 leaked img_b"
            assert len(saved_user_turns_matching(base_url, sess_a["id"], "IDENTICAL_TEXT")) == 1
            draft = composer_state(page)
            assert draft["text"] == "IDENTICAL_TEXT", f"A3 same-text draft was cleared!: {draft}"
            assert draft["imageCount"] == 1 and draft["imageAlts"] == ["img_b.png"], f"A3 draft image mutated: {draft}"
            print("PASS A3: same text different attachment reused landed turn and did not clear composer or consume img_b")

            # ================================================================
            # SUITE A4: Web 连续两次 400 后成功 + 期间修改草稿(新文字+蓝图) + 模型/思考参数核对
            # ================================================================
            page.locator("#composerImagesStrip .composer-img-rm").click()
            stream_reqs.clear()
            upstream.clear()
            upstream.enqueue(
                {"status": 400, "error": "synthetic-400-consec-1"},
                {"status": 400, "error": "synthetic-400-consec-2"},
                {"status": 200, "text": "RETRY_CONSEC_OK"},
            )
            page.select_option("#chatThinking", "high")
            page.fill("#composerInput", "CONSEC_MSG")
            attach_synthetic_image(page, "img_a4.png", png_a4)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")
            page.click("#btnSend")
            page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")

            # Modify live draft to different text + blue image AND change thinking level to "low"
            clear_composer_images(page)
            page.fill("#composerInput", "LIVE_DRAFT_BLUE")
            attach_synthetic_image(page, "img_b.png", png_b)
            page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")
            page.select_option("#chatThinking", "low")

            # 1st retry -> fails again (consecutive failure)
            page.click("#streamErrorNotice .btn-stream-retry")
            page.wait_for_function("() => document.querySelector('#streamErrorNotice')?.innerText.includes('synthetic-400-consec-2')")
            draft = composer_state(page)
            assert draft["text"] == "LIVE_DRAFT_BLUE" and draft["imageCount"] == 1 and draft["imageAlts"] == ["img_b.png"], f"A4 retry1 mutated live draft: {draft}"

            # 2nd retry -> succeeds
            page.click("#streamErrorNotice .btn-stream-retry")
            page.wait_for_function("() => document.body.innerText.includes('RETRY_CONSEC_OK')")

            assert len(stream_reqs) == 3
            assert stream_reqs[0]["content"] == "CONSEC_MSG" and len(stream_reqs[0]["images"]) == 1
            reuse_id = stream_reqs[1].get("reuseTurnId", 0)
            reuse_ver = stream_reqs[1].get("reuseTurnVersion", "")
            assert reuse_id > 0 and reuse_ver, f"A4 retry1 missing reuseTurnId/Version: {stream_reqs[1]}"
            assert stream_reqs[2].get("reuseTurnId") == reuse_id and stream_reqs[2].get("reuseTurnVersion") == reuse_ver
            for idx, r in enumerate(stream_reqs):
                assert r["model"] == "synth-model-a", f"req {idx} model mismatch: {r.get('model')}"
                assert r.get("thinkingLevel") == "high", f"req {idx} thinkingLevel mismatch: {r.get('thinkingLevel')}"
            for idx in (1, 2):
                assert stream_reqs[idx]["content"] == "" and stream_reqs[idx]["images"] == [], f"A4 retry {idx} must not resend payload"

            # Exact count of original text & red image in EVERY upstream payload must stay (1, 1)!
            counts_a4 = [count_in_upstream_payload(req, "CONSEC_MSG", b64_a4) for req in upstream.requests]
            assert counts_a4 == [(1, 1), (1, 1), (1, 1)], f"A4 upstream counts duplicated!: {counts_a4}"
            leaked_a4 = [count_in_upstream_payload(req, "LIVE_DRAFT_BLUE", b64_b) for req in upstream.requests]
            assert leaked_a4 == [(0, 0), (0, 0), (0, 0)], f"A4 live draft leaked into upstream!: {leaked_a4}"
            # Final saved user turn count in session must stay 1!
            saved_a4 = saved_user_turns_matching(base_url, sess_a["id"], "CONSEC_MSG")
            assert len(saved_a4) == 1 and saved_a4[0]["id"] == reuse_id, f"A4 saved user turn count != 1: {saved_a4}"
            draft = composer_state(page)
            assert draft["text"] == "LIVE_DRAFT_BLUE" and draft["imageCount"] == 1 and draft["imageAlts"] == ["img_b.png"], f"A4 final draft mutated: {draft}"
            print("PASS A4: Web consecutive-failure retry kept upstream counts [(1,1),(1,1),(1,1)], saved user turn count=1, live draft isolated")

            # Clean draft after A4
            clear_composer_images(page)
            page.fill("#composerInput", "")

            # ================================================================
            # SUITE A4b: Turn edited before Retry -> invalidated cleanly (no stale reuse)
            # ================================================================
            stream_reqs.clear()
            upstream.clear()
            upstream.enqueue({"status": 400, "error": "synthetic-400-before-edit"})
            page.fill("#composerInput", "EDIT_INVALIDATE_MSG")
            page.click("#btnSend")
            page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")
            landed_edit_turns = saved_user_turns_matching(base_url, sess_a["id"], "EDIT_INVALIDATE_MSG")
            assert len(landed_edit_turns) == 1
            # Mutate the turn on the server (simulating another tab/API edit) so client hits 409 retry_turn_stale
            api_json(base_url, "/api/turns", {"id": landed_edit_turns[0]["id"], "content": "EDIT_INVALIDATE_MSG_MODIFIED"}, method="PUT")
            page.click("#streamErrorNotice .btn-stream-retry")
            page.wait_for_selector("#streamErrorNotice", state="hidden")
            assert len(upstream.requests) == 1, "A4b stale edited turn must not dispatch to upstream!"
            print("PASS A4b: server-side edit invalidated retry via atomic 409 retry_turn_stale")

            # ================================================================
            # SUITE A5: 切档 (Session switch clears error card & prevents cross-session retry)
            # ================================================================
            stream_reqs.clear()
            upstream.clear()
            upstream.enqueue({"status": 400, "error": "synthetic-400-switch"})
            page.fill("#composerInput", "SWITCH_SESSION_MSG")
            page.click("#btnSend")
            page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")

            select_card_session(page, "Card Beta")
            assert page.locator("#streamErrorNotice").is_hidden(), "A5 streamErrorNotice must be hidden after session switch"
            assert len(stream_reqs) == 1
            print("PASS A5: session switch cleared error notice")

            # ================================================================
            # SUITE B: Per-card world_rules.json dirty-draft protection
            #   (mode switch, export refresh, validation failure, card switch,
            #    late async load, explicit confirmation before discard)
            # ================================================================
            select_card_session(page, "Card Alpha")

            # Open right pane -> Inspector -> 正则与卡片 tab
            if page.locator("#tabInspector").is_hidden():
                page.click("#btnToggleRight")
            page.wait_for_selector("#tabInspector", state="visible")
            page.click("#tabInspector")
            page.wait_for_selector("#subtabMeta", state="visible")
            page.click("#subtabMeta")
            page.wait_for_selector("#inspectorCompatWorkspace", state="visible")

            # Expand world_rules.json on Card Alpha
            page.click(".compat-sidecar-summary")
            page.wait_for_selector("#sidecarRulesEditor", state="visible")
            page.wait_for_function("() => document.getElementById('sidecarRulesEditor').value.includes('version')")

            dirty_draft = '{\n  "version": 1,\n  "rules": [\n    { "id": "unsaved_dirty_rule" }\n  ],\n  "mirrors": []\n}'
            page.fill("#sidecarRulesEditor", dirty_draft)
            page.wait_for_selector(".compat-sidecar-dirty-badge", state="visible")
            page.wait_for_selector("#btnDiscardSidecarDraft", state="visible")

            # B1: Mode switch to hybrid -> mode saved, dirty draft preserved!
            page.click('button[data-workspace-mode="hybrid"]')
            page.wait_for_function('() => document.querySelector(\'button[data-workspace-mode="hybrid"]\')?.classList.contains("is-active")')
            assert page.input_value("#sidecarRulesEditor") == dirty_draft, "B1 mode switch overwrote dirty sidecar draft!"
            assert page.locator(".compat-sidecar-dirty-badge").is_visible(), "B1 dirty badge lost after mode switch"
            print("PASS B1: mode switch saved hybrid and preserved unsaved world_rules.json draft")

            # B2: Export refresh -> workspace refreshed, dirty draft preserved!
            page.click("#btnExportCardWorkspace")
            page.wait_for_selector(".compat-export-ok", state="visible")
            assert page.input_value("#sidecarRulesEditor") == dirty_draft, "B2 export refresh overwrote dirty sidecar draft!"
            print("PASS B2: workspace export refresh preserved unsaved world_rules.json draft")

            # B3: Validation failure (invalid JSON / HTTP 400) -> preserved across mode switch!
            invalid_draft = '{"version": 999, "rules": "not-an-array"}'
            page.fill("#sidecarRulesEditor", invalid_draft)
            page.click("#btnSaveSidecarRules")
            page.wait_for_selector("#sidecarFieldErrors", state="visible")
            assert page.input_value("#sidecarRulesEditor") == invalid_draft, "B3 validation failure cleared draft"

            # Switch mode again while validation error is shown -> both draft and error banner persist!
            page.click('button[data-workspace-mode="workspace_first"]')
            page.wait_for_function('() => document.querySelector(\'button[data-workspace-mode="workspace_first"]\')?.classList.contains("is-active")')
            assert page.input_value("#sidecarRulesEditor") == invalid_draft, "B3 mode switch after validation error lost draft"
            assert page.locator("#sidecarFieldErrors").is_visible(), "B3 validation error banner lost after mode switch"
            print("PASS B3: validation error and dirty draft preserved across re-renders")

            if screenshot_dir:
                page.screenshot(path=str(screenshot_dir / "shot_sidecar_dirty_preserved.png"))

            # B4: Switch to Card Beta -> isolated clean state; switch back to Card Alpha -> draft intact!
            # Also test B5: Late async load on Card Beta!
            page.evaluate(
                """(cardBId) => {
                  const origFetch = window.fetch.bind(window);
                  window.__origSidecarFetch = origFetch;
                  window.__releaseSidecarLoad = null;
                  window.fetch = (input, init) => {
                    const url = typeof input === 'string' ? input : (input?.url || '');
                    const method = (init?.method || 'GET').toUpperCase();
                    if (method === 'GET' && url.includes('/api/cards/sidecar') && url.includes(encodeURIComponent(cardBId))) {
                      return new Promise((resolve, reject) => {
                        window.__releaseSidecarLoad = () => origFetch(input, init).then(resolve, reject);
                      });
                    }
                    return origFetch(input, init);
                  };
                }""",
                card_b["id"],
            )

            select_card_session(page, "Card Beta")
            if page.locator("#tabInspector").is_hidden():
                page.click("#btnToggleRight")
            page.click("#tabInspector")
            page.click("#subtabMeta")
            page.wait_for_selector("#inspectorCompatWorkspace", state="visible")
            # Card Beta's sidecar editor must start closed & NOT have Card Alpha's draft
            assert not page.evaluate("() => document.querySelector('.compat-sidecar-details')?.open"), "B4 Card Beta inherited Card Alpha open state"

            # Expand Card Beta -> triggers delayed GET /api/cards/sidecar
            page.click(".compat-sidecar-summary")
            page.wait_for_selector("#sidecarRulesEditor", state="visible")
            late_draft = '{"version":1,"rules":[{"id":"typed_before_late_load"}],"mirrors":[]}'
            page.fill("#sidecarRulesEditor", late_draft)
            # Now release the delayed GET response!
            page.evaluate("() => { if (window.__releaseSidecarLoad) window.__releaseSidecarLoad(); if (window.__origSidecarFetch) window.fetch = window.__origSidecarFetch; }")
            page.wait_for_timeout(400)
            assert page.input_value("#sidecarRulesEditor") == late_draft, "B5 late async sidecar load overwrote dirty draft!"
            print("PASS B4+B5: per-card isolation and late async load did not overwrite dirty draft")

            # Switch back to Card Alpha -> Card Alpha's invalid_draft & open state still intact!
            select_card_session(page, "Card Alpha")
            if page.locator("#tabInspector").is_hidden():
                page.click("#btnToggleRight")
            page.click("#tabInspector")
            page.click("#subtabMeta")
            page.wait_for_selector("#inspectorCompatWorkspace", state="visible")
            assert page.evaluate("() => document.querySelector('.compat-sidecar-details')?.open"), "B4 Card Alpha open state lost on return"
            assert page.input_value("#sidecarRulesEditor") == invalid_draft, "B4 Card Alpha dirty draft lost on return"
            print("PASS B4-return: switching back to Card Alpha restored its unsaved draft")

            # B6: Explicit confirmation before discarding dirty draft
            page.click("#btnDiscardSidecarDraft")
            page.wait_for_selector("#appPromptDialog[open]", state="visible")
            if screenshot_dir:
                page.screenshot(path=str(screenshot_dir / "shot_sidecar_discard_confirm.png"))
            # Cancel first (Escape) -> draft must remain intact!
            page.keyboard.press("Escape")
            page.wait_for_selector("#appPromptDialog", state="hidden")
            assert page.input_value("#sidecarRulesEditor") == invalid_draft, "B6 Escape discard prompt unexpectedly discarded draft"

            # Confirm discard -> draft restored to default template & dirty badge hidden!
            page.click("#btnDiscardSidecarDraft")
            page.wait_for_selector("#appPromptDialog[open]", state="visible")
            page.click("#appPromptDialog .prompt-btn-confirm")
            page.wait_for_selector("#appPromptDialog", state="hidden")
            restored = json.loads(page.input_value("#sidecarRulesEditor"))
            assert restored == {"version": 1, "rules": [], "mirrors": []}, f"B6 unexpected restored template: {restored}"
            assert page.locator(".compat-sidecar-dirty-badge").is_hidden(), "B6 dirty badge still visible after discard"
            print("PASS B6: explicit confirmation dialog protected and cleanly discarded dirty draft")

            # ================================================================
            # SUITE A6: Desktop WebView2 preload catchup authorization revocation
            # ================================================================
            desktop_ctx = browser.new_context(viewport={"width": 1280, "height": 800})
            desktop_page = desktop_ctx.new_page()
            desktop_page.add_init_script(
                """(() => {
                  window.__ptCatchupActive = true;
                  window.__ptArchiveStreamCalls = [];
                  window.__ptClaimCatchup = () => ({
                    request: async (payload) => {
                      if (payload?.action === 'revoke') window.__ptCatchupActive = false;
                      return {
                        ok: true,
                        scope: 'desktop-scope-v1',
                        model: 'synth-model-a',
                        protocol: 'openai',
                        window: 16384,
                        active: window.__ptCatchupActive,
                        remainingCalls: window.__ptCatchupActive ? 8 : 0,
                        remainingInput: window.__ptCatchupActive ? 65536 : 0,
                        expiresAt: Date.now() + 600000
                      };
                    },
                    stream: async (body, signal) => {
                      window.__ptArchiveStreamCalls.push(body);
                      const { catchupScope, ...rest } = body || {};
                      return fetch('/api/chat/stream', {
                        method: 'POST',
                        credentials: 'same-origin',
                        headers: { 'Content-Type': 'application/json' },
                        body: JSON.stringify(rest),
                        signal
                      });
                    }
                  });
                })();"""
            )
            desktop_stream_reqs = []

            def on_desktop_req(req):
                if req.url.endswith("/api/chat/stream") and req.method == "POST":
                    try:
                        desktop_stream_reqs.append(json.loads(req.post_data or "{}"))
                    except Exception:
                        desktop_stream_reqs.append({})

            desktop_page.on("request", on_desktop_req)
            desktop_page.goto(base_url, wait_until="networkidle")
            select_card_session(desktop_page, "Card Alpha")
            desktop_page.wait_for_timeout(200)

            upstream.clear()
            upstream.enqueue(
                {"status": 400, "error": "synthetic-400-catchup-1"},
                {"status": 400, "error": "synthetic-400-catchup-2"},
                {"status": 200, "text": "DESKTOP_REVOKED_OK"},
            )

            # 1st send: trusted user click with red image + active catchup -> uses archiveChannel.stream with catchupScope
            desktop_page.fill("#composerInput", "DESKTOP_CATCHUP_MSG")
            attach_synthetic_image(desktop_page, "img_a6.png", png_a6)
            desktop_page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")
            desktop_page.click("#btnSend")
            desktop_page.wait_for_selector("#streamErrorNotice .btn-stream-retry", state="visible")
            calls_after_1 = desktop_page.evaluate("() => window.__ptArchiveStreamCalls.length")
            assert calls_after_1 == 1, f"A6 expected 1 archiveChannel.stream call on initial trusted send, got {calls_after_1}"
            first_scope = desktop_page.evaluate("() => window.__ptArchiveStreamCalls[0]?.catchupScope || ''")
            assert first_scope == "desktop-scope-v1", f"A6 unexpected first catchupScope: {first_scope}"

            # Modify desktop live draft to different text + blue image between failures
            clear_composer_images(desktop_page)
            desktop_page.fill("#composerInput", "DESKTOP_DRAFT_BLUE")
            attach_synthetic_image(desktop_page, "img_b.png", png_b)
            desktop_page.wait_for_function("() => document.querySelectorAll('#composerImagesStrip .composer-img-chip').length === 1")

            # Synthetic untrusted .click() while catchup is STILL active -> must NOT reuse trustedSubmit, must reuse landed turn!
            desktop_page.evaluate("() => document.querySelector('#streamErrorNotice .btn-stream-retry').click()")
            desktop_page.wait_for_function("() => document.querySelector('#streamErrorNotice')?.innerText.includes('synthetic-400-catchup-2')")
            calls_after_untrusted = desktop_page.evaluate("() => window.__ptArchiveStreamCalls.length")
            assert calls_after_untrusted == 1, f"A6 untrusted retry reused trustedSubmit/archiveChannel!: {calls_after_untrusted}"
            assert not desktop_stream_reqs[1].get("catchupScope"), "A6 untrusted retry leaked catchupScope"
            assert desktop_stream_reqs[1].get("reuseTurnId", 0) > 0 and desktop_stream_reqs[1].get("content") == "" and desktop_stream_reqs[1].get("images") == []

            # Revoke catchup authorization in desktop panel
            if desktop_page.locator("#tabMemory").is_hidden():
                desktop_page.click("#btnToggleRight")
            desktop_page.wait_for_selector("#tabMemory", state="visible")
            desktop_page.click("#tabMemory")
            desktop_page.wait_for_selector("#btnCatchupRevoke", state="visible")
            desktop_page.click("#btnCatchupRevoke")
            desktop_page.wait_for_timeout(300)

            # Trusted real user click on Retry AFTER revocation -> must NOT reuse revoked catchupScope, must reuse landed turn!
            desktop_page.click("#streamErrorNotice .btn-stream-retry")
            desktop_page.wait_for_function("() => document.body.innerText.includes('DESKTOP_REVOKED_OK')")
            calls_after_revoked = desktop_page.evaluate("() => window.__ptArchiveStreamCalls.length")
            assert calls_after_revoked == 1, f"A6 revoked catchup still used archiveChannel.stream!: {calls_after_revoked}"
            assert not desktop_stream_reqs[2].get("catchupScope"), f"A6 revoked catchup leaked scope: {desktop_stream_reqs[2]}"
            assert desktop_stream_reqs[2].get("reuseTurnId") == desktop_stream_reqs[1].get("reuseTurnId")

            # Verify desktop upstream counts stayed exact (1, 1) on every attempt, saved user turn count == 1, and live draft untouched!
            counts_a6 = [count_in_upstream_payload(req, "DESKTOP_CATCHUP_MSG", b64_a6) for req in upstream.requests]
            assert counts_a6 == [(1, 1), (1, 1), (1, 1)], f"A6 desktop upstream counts duplicated!: {counts_a6}"
            leaked_a6 = [count_in_upstream_payload(req, "DESKTOP_DRAFT_BLUE", b64_b) for req in upstream.requests]
            assert leaked_a6 == [(0, 0), (0, 0), (0, 0)], f"A6 desktop live draft leaked into upstream!: {leaked_a6}"
            saved_a6 = saved_user_turns_matching(base_url, sess_a["id"], "DESKTOP_CATCHUP_MSG")
            assert len(saved_a6) == 1, f"A6 desktop saved user turn count != 1: {saved_a6}"
            desktop_draft = composer_state(desktop_page)
            assert desktop_draft["text"] == "DESKTOP_DRAFT_BLUE" and desktop_draft["imageCount"] == 1 and desktop_draft["imageAlts"] == ["img_b.png"], f"A6 desktop draft mutated: {desktop_draft}"
            print("PASS A6: desktop WebView2 consecutive-failure retry kept upstream [(1,1),(1,1),(1,1)], saved user turn count=1, draft isolated, revoked catchup blocked")

            desktop_ctx.close()
            browser.close()
    finally:
        if proc is not None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except Exception:
                proc.kill()
        upstream.close()
        shutil.rmtree(tmp_dir, ignore_errors=True)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--binary", default="/tmp/pi-tavern-verify")
    ap.add_argument("--screenshots", default="")
    args = ap.parse_args()
    shot_dir = Path(args.screenshots) if args.screenshots else None
    if shot_dir:
        shot_dir.mkdir(parents=True, exist_ok=True)
    run_tests(Path(args.binary), shot_dir)
    print("ALL DUAL-END NEGATIVE REGRESSION TESTS PASSED")


if __name__ == "__main__":
    main()
