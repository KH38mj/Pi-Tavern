#!/usr/bin/env python3
"""Live loopback regression for stable prefix, dynamic tail and vision attachments.

Reuses the synthetic Lab helpers from scripts/test-memory-history.py against an
isolated exe and a loopback OpenAI-compatible upstream. Only fixed test markers
and JSON counts are printed; captured payloads are never dumped.
"""
import argparse
import base64
import http.server
import importlib.util
import json
from pathlib import Path
import struct
import sys
import tempfile
import threading
import zlib

ROOT = Path(__file__).resolve().parents[1]


def load_history_module():
    path = Path(__file__).resolve().parent / "test-memory-history.py"
    spec = importlib.util.spec_from_file_location("pt_prefix_memory_fixture", path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


mh = load_history_module()

HOST = mh.HOST
REPLY = "PTPFXREPLY"
STATIC_DESC = "PTPFXSTATICDESC 稳定角色设定，跨回合不得变化。"
GREET = "PTPFXGREET 合成问候。"
KEYWORD = "PTPFXKEYWORD"
TAIL_MARK = "PTPFXTAILMARK"
MOOD_OLD = "PTPFXMOODCALM"
MOOD_NEW = "PTPFXMOODSTORM"
USER1_MARK = "PTPFXUSER1"
USER2_MARK = "PTPFXUSER2"
IMAGE_NAME = "geom.png"
CARD_NAME = "合成前缀实测卡"
TAIL_PREFIX = "<worldinfo_active_context>"


def make_geometry_png_base64():
    """Build a deterministic 8x8 geometric pattern PNG without external deps."""
    width = height = 8
    rows = []
    for y in range(height):
        row = bytearray([0])
        for x in range(width):
            if x == y or x + y == width - 1:
                color = (24, 24, 24)
            elif (x // 2 + y // 2) % 2 == 0:
                color = (220, 46, 46)
            else:
                color = (32, 86, 200)
            row.extend(color)
        rows.append(bytes(row))

    def chunk(kind, data):
        crc = zlib.crc32(kind + data) & 0xFFFFFFFF
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", crc)

    png = (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(b"".join(rows)))
        + chunk(b"IEND", b"")
    )
    return base64.b64encode(png).decode("ascii")


IMG_B64 = make_geometry_png_base64()
IMG_DATA_URL = "data:image/png;base64," + IMG_B64


class PrefixCaptureHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def handle_one_request(self):
        # A bundled runtime availability probe can disconnect before HTTP.
        try:
            super().handle_one_request()
        except ConnectionResetError:
            if getattr(self, "raw_requestline", b""):
                raise

    def log_message(self, *args):
        pass

    def _json(self, payload):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path.split("?", 1)[0] != "/v1/models":
            self.send_error(404)
            return
        self._json({"data": [{"id": "ptdev"}]})

    def do_POST(self):
        if self.path.split("?", 1)[0] != "/v1/chat/completions":
            self.send_error(404)
            return
        length = int(self.headers.get("Content-Length", "0") or "0")
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception:
            body = {}
        with self.server.lock:
            self.server.records.append({"body": body})
        if not body.get("stream", False):
            self._json({
                "id": "chatcmpl-prefix",
                "object": "chat.completion",
                "choices": [{
                    "index": 0,
                    "message": {"role": "assistant", "content": REPLY},
                    "finish_reason": "stop",
                }],
                "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
            })
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        chunks = [
            {"choices": [{"index": 0, "delta": {"role": "assistant", "content": REPLY}, "finish_reason": None}]},
            {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
             "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}},
        ]
        for chunk in chunks:
            payload = json.dumps(chunk, ensure_ascii=False)
            self.wfile.write(f"data: {payload}\n\n".encode("utf-8"))
        self.wfile.write(b"data: [DONE]\n\n")


class PrefixCaptureServer(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), PrefixCaptureHandler)
        self.records = []
        self.lock = threading.Lock()

    def endpoint(self):
        return f"http://{HOST}:{self.server_port}"

    def clear(self):
        with self.lock:
            self.records.clear()

    def snapshot(self):
        with self.lock:
            return list(self.records)

    def __enter__(self):
        self.thread = threading.Thread(target=self.serve_forever, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, *args):
        self.shutdown()
        self.server_close()


def make_card(lab):
    cards_dir = lab.tmp / "data" / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    card = {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": CARD_NAME,
            "description": STATIC_DESC,
            "first_mes": GREET,
            "creator": "ptdev",
            "character_book": {
                "entries": [{
                    "uid": 1,
                    "id": 1,
                    "comment": "实时心情",
                    "keys": [KEYWORD],
                    "key": [KEYWORD],
                    "secondary_keys": [],
                    "content": f"实时状态：心情={{{{getvar::mood}}}} {TAIL_MARK}",
                    "constant": False,
                    "enabled": True,
                    "selective": False,
                    "position": 0,
                    "order": 100,
                    "insertion_order": 100,
                    "extensions": {},
                }],
            },
        },
    }
    (cards_dir / "synthetic-prefix.json").write_text(json.dumps(card, ensure_ascii=False), encoding="utf-8")
    mh.api(lab, "cards/scan", {"dir": str(cards_dir)})
    cards = mh.api(lab, "cards").get("cards", [])
    found = next((c for c in cards if c.get("name") == CARD_NAME), None)
    if not found:
        raise RuntimeError("synthetic_card_missing")
    return found["id"]


def set_mood(lab, sid, mood):
    mh.api(lab, "sessions/vars", {"sessionId": sid, "varsJson": json.dumps({"mood": mood})})


def run_turn(lab, server, sid, content, images=None):
    server.clear()
    payload = {"sessionId": sid, "content": content}
    if images:
        payload["images"] = images
    raw = mh.http_raw(lab, "chat/stream", payload, timeout=180)
    mh.verify_stream(raw, "done")
    turns = mh.api(lab, "sessions/detail?id=" + sid)["turns"]
    if turns[-1]["role"] != "assistant" or turns[-1]["content"] != REPLY:
        raise RuntimeError("reply_not_saved")
    records = server.snapshot()
    if len(records) != 1:
        raise RuntimeError("unexpected_request_count")
    return records[0]["body"]


def canon(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))


def count_marker(obj, marker):
    return canon(obj).count(marker)


def text_of(content):
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        parts = []
        for part in content:
            if isinstance(part, dict) and part.get("type") == "text":
                parts.append(str(part.get("text", "")))
        return "\n".join(parts)
    return ""


def base_message(message):
    if isinstance(message, dict) and message.get("role") == "user":
        content = message.get("content")
        if isinstance(content, list):
            parts = [
                part for part in content
                if not (isinstance(part, dict) and part.get("type") == "text" and TAIL_MARK in str(part.get("text", "")))
            ]
            if len(parts) != len(content):
                if len(parts) == 1 and isinstance(parts[0], dict) and parts[0].get("type") == "text":
                    return {"role": "user", "content": str(parts[0].get("text", ""))}
                return {"role": "user", "content": parts}
        elif isinstance(content, str) and TAIL_MARK in content:
            return {"role": "user", "content": content.split(TAIL_PREFIX, 1)[0].rstrip()}
    return message


def image_part_count(messages):
    total = 0
    for message in messages:
        content = message.get("content") if isinstance(message, dict) else None
        if isinstance(content, list):
            total += sum(
                1 for part in content
                if isinstance(part, dict) and part.get("type") in ("image_url", "input_image")
            )
    return total


def examine(body):
    messages = body.get("messages")
    if not isinstance(messages, list) or not messages:
        raise RuntimeError("missing_messages")
    first = messages[0] if isinstance(messages[0], dict) else {}
    if first.get("role") != "system":
        raise RuntimeError("missing_static_system")
    last_user_idx = -1
    for index, message in enumerate(messages):
        if isinstance(message, dict) and message.get("role") == "user":
            last_user_idx = index
    if last_user_idx < 1:
        raise RuntimeError("missing_latest_user")
    tail_indices = [
        index for index, message in enumerate(messages)
        if isinstance(message, dict) and TAIL_MARK in canon(message)
    ]
    history = []
    for message in messages[1:last_user_idx]:
        if not isinstance(message, dict):
            continue
        if message.get("role") == "system" and TAIL_MARK in canon(message):
            continue
        history.append(base_message(message))
    tools = body.get("tools") if isinstance(body.get("tools"), list) else []
    return {
        "messages": messages,
        "static_system": canon(first),
        "tools": canon(tools),
        "tools_count": len(tools),
        "last_user_idx": last_user_idx,
        "latest": messages[last_user_idx],
        "latest_base": canon(base_message(messages[last_user_idx])),
        "history": history,
        "history_canon": canon(history),
        "tail_indices": tail_indices,
    }


def analyze(turn1, turn2):
    checks = []

    def check(name, ok):
        checks.append({"name": name, "ok": bool(ok)})

    first = examine(turn1)
    second = examine(turn2)
    check("static_system_present", STATIC_DESC in first["static_system"])
    check("static_system_stable", first["static_system"] == second["static_system"])
    check("static_marker_once", [count_marker(turn1, STATIC_DESC), count_marker(turn2, STATIC_DESC)] == [1, 1])
    check("tools_present", first["tools_count"] > 0 and first["tools_count"] == second["tools_count"])
    check("tools_stable", first["tools"] == second["tools"])

    check("history_prefix_stable",
          len(second["history"]) >= len(first["history"])
          and second["history"][:len(first["history"])] == first["history"])
    check("history_append_only", len(second["history"]) == len(first["history"]) + 2)
    check("turn1_history_has_greeting",
          len(first["history"]) >= 1 and count_marker(first["history"][0], GREET) == 1)

    new_history = second["history"][len(first["history"]):]
    check("turn1_input_in_history",
          len(new_history) == 2
          and canon(new_history[0]) == first["latest_base"]
          and new_history[0].get("role") == "user")
    check("assistant_reply_in_history",
          len(new_history) == 2
          and new_history[1].get("role") == "assistant"
          and REPLY in text_of(new_history[1].get("content")))

    check("latest_input_once",
          [count_marker(turn1, USER1_MARK), count_marker(turn2, USER2_MARK)] == [1, 1])
    check("latest_input_only_in_latest_message",
          count_marker(first["latest"], USER1_MARK) == 1
          and count_marker(second["latest"], USER2_MARK) == 1)
    check("turn1_input_not_duplicated_in_turn2", count_marker(turn2, USER1_MARK) == 1)
    check("greeting_once", [count_marker(turn1, GREET), count_marker(turn2, GREET)] == [1, 1])

    check("tail_once", [count_marker(turn1, TAIL_MARK), count_marker(turn2, TAIL_MARK)] == [1, 1])
    check("tail_single_message",
          len(first["tail_indices"]) == 1 and len(second["tail_indices"]) == 1)
    check("tail_not_in_history",
          count_marker(first["history"], TAIL_MARK) == 0
          and count_marker(second["history"], TAIL_MARK) == 0)
    check("tail_position_near_latest_user",
          len(first["tail_indices"]) == 1
          and len(second["tail_indices"]) == 1
          and first["tail_indices"][0] in (first["last_user_idx"] - 1, first["last_user_idx"])
          and second["tail_indices"][0] in (second["last_user_idx"] - 1, second["last_user_idx"]))

    mood_old = [count_marker(turn1, MOOD_OLD), count_marker(turn2, MOOD_OLD)]
    mood_new = [count_marker(turn1, MOOD_NEW), count_marker(turn2, MOOD_NEW)]
    check("mood_turn1_old_only", mood_old[0] == 1 and mood_new[0] == 0)
    check("mood_turn2_new_only", mood_old[1] == 0 and mood_new[1] == 1)
    check("mood_not_in_static_system",
          MOOD_OLD not in first["static_system"] and MOOD_NEW not in first["static_system"]
          and MOOD_OLD not in second["static_system"] and MOOD_NEW not in second["static_system"])
    first_tail = first["messages"][first["tail_indices"][0]] if len(first["tail_indices"]) == 1 else {}
    second_tail = second["messages"][second["tail_indices"][0]] if len(second["tail_indices"]) == 1 else {}
    check("mood_live_in_tail",
          count_marker(first_tail, MOOD_OLD) == 1
          and count_marker(first_tail, MOOD_NEW) == 0
          and count_marker(second_tail, MOOD_NEW) == 1
          and count_marker(second_tail, MOOD_OLD) == 0)

    image_parts = [image_part_count(first["messages"]), image_part_count(second["messages"])]
    image_b64 = [count_marker(turn1, IMG_B64), count_marker(turn2, IMG_B64)]
    check("image_part_once", image_parts == [1, 1])
    check("image_b64_once", image_b64 == [1, 1])
    check("image_in_turn1_latest", count_marker(first["latest"], IMG_B64) == 1)
    check("image_preserved_in_history",
          len(new_history) == 2 and count_marker(new_history[0], IMG_B64) == 1)
    check("turn2_latest_has_no_image", count_marker(second["latest"], IMG_B64) == 0)

    counts = {
        "messages": [len(first["messages"]), len(second["messages"])],
        "static_system_bytes": [len(first["static_system"]), len(second["static_system"])],
        "static_system_stable": int(first["static_system"] == second["static_system"]),
        "static_marker_counts": [count_marker(turn1, STATIC_DESC), count_marker(turn2, STATIC_DESC)],
        "tools_counts": [first["tools_count"], second["tools_count"]],
        "tools_stable": int(first["tools"] == second["tools"]),
        "history_lengths": [len(first["history"]), len(second["history"])],
        "history_prefix_stable": int(
            len(second["history"]) >= len(first["history"])
            and second["history"][:len(first["history"])] == first["history"]
        ),
        "history_growth": len(second["history"]) - len(first["history"]),
        "latest_input_counts": [count_marker(turn1, USER1_MARK), count_marker(turn2, USER2_MARK)],
        "turn1_input_turn2_count": count_marker(turn2, USER1_MARK),
        "greeting_counts": [count_marker(turn1, GREET), count_marker(turn2, GREET)],
        "tail_counts": [count_marker(turn1, TAIL_MARK), count_marker(turn2, TAIL_MARK)],
        "tail_message_counts": [len(first["tail_indices"]), len(second["tail_indices"])],
        "mood_old_counts": mood_old,
        "mood_new_counts": mood_new,
        "image_part_counts": image_parts,
        "image_b64_counts": image_b64,
    }
    parity = {
        "system": [first["static_system"], second["static_system"]],
        "tools": [first["tools"], second["tools"]],
        "history": [first["history_canon"], second["history_canon"]],
        "latest_base": [first["latest_base"], second["latest_base"]],
    }
    return checks, counts, parity


def run_mode(binary, runtime, mode):
    checks = []
    counts = {}
    parity = {}
    try:
        with tempfile.TemporaryDirectory(prefix="ptprefix-") as temp, PrefixCaptureServer() as server:
            root = Path(temp)
            with mh.open_fixture_db(binary, root, runtime) as lab:
                mh.configure(lab, mode, server.endpoint())
                card_id = make_card(lab)
                sid = mh.create_session(lab, card_id, "前缀实测", 1)
                set_mood(lab, sid, MOOD_OLD)
                turn1 = run_turn(
                    lab, server, sid,
                    f"{USER1_MARK} {KEYWORD} 第一轮输入。",
                    images=[{"dataUrl": IMG_DATA_URL, "name": IMAGE_NAME}],
                )
                set_mood(lab, sid, MOOD_NEW)
                turn2 = run_turn(lab, server, sid, f"{USER2_MARK} {KEYWORD} 第二轮输入。")
                checks, counts, parity = analyze(turn1, turn2)
    except Exception as exc:
        checks.append({"name": "runtime_error", "ok": False, "error": type(exc).__name__})
    red = [c["name"] for c in checks if not c["ok"]]
    return {
        "mode": mode,
        "ok": bool(checks) and not red,
        "red": red,
        "counts": counts,
    }, parity


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="isolated pi-tavern exe; builds temp exe when omitted")
    parser.add_argument("--runtime", default="", help="bundled Pi runtime dir; enables real pi_rpc run")
    args = parser.parse_args()

    runtime = None
    if args.runtime:
        runtime_path = Path(args.runtime).resolve()
        if not runtime_path.is_dir():
            print(json.dumps({"ok": False, "error": "runtime_dir_missing"}, separators=(",", ":")))
            return 2
        runtime = runtime_path

    modes = ["direct"] + (["pi_rpc"] if runtime is not None else [])
    paths = []
    parities = {}
    try:
        with mh.resolve_binary(args.binary) as binary:
            for mode in modes:
                result, parity = run_mode(binary, runtime, mode)
                paths.append(result)
                if parity:
                    parities[mode] = parity
    except Exception as exc:
        print(json.dumps({"ok": False, "error": type(exc).__name__}, separators=(",", ":")))
        return 2

    parity_checks = []
    if "direct" in parities and "pi_rpc" in parities:
        d = parities["direct"]
        p = parities["pi_rpc"]

        def check(name, ok):
            parity_checks.append({"name": name, "ok": bool(ok)})

        check("parity_system_turn1", d["system"][0] == p["system"][0])
        check("parity_system_turn2", d["system"][1] == p["system"][1])
        check("parity_tools_turn1", d["tools"][0] == p["tools"][0])
        check("parity_tools_turn2", d["tools"][1] == p["tools"][1])
        check("parity_history_turn1", d["history"][0] == p["history"][0])
        check("parity_history_turn2", d["history"][1] == p["history"][1])
        check("parity_latest_base_turn1", d["latest_base"][0] == p["latest_base"][0])
        check("parity_latest_base_turn2", d["latest_base"][1] == p["latest_base"][1])

    red_parity = [c["name"] for c in parity_checks if not c["ok"]]
    parity_block = {
        "compared": bool(parity_checks),
        "ok": not red_parity if parity_checks else None,
        "red": red_parity,
        "checks": parity_checks,
    }
    ok = (
        bool(paths)
        and all(path.get("ok") for path in paths)
        and len(paths) == len(modes)
        and not red_parity
    )
    print(json.dumps(
        {"ok": ok, "paths": paths, "parity": parity_block},
        ensure_ascii=False, separators=(",", ":"),
    ))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
