#!/usr/bin/env python3
"""Loopback regression for M3 context budget settings, history preservation and overflow.

Reuses the synthetic Lab helpers from scripts/test-memory-history.py against an
isolated exe and a loopback OpenAI-compatible server. Only constants emitted by
this test are asserted or reported; no personal Pi config, real cards, real
chats, credentials or non-loopback endpoints are touched.
"""
import argparse
import importlib.util
import http.server
import json
import os
from pathlib import Path
import re
import shutil
import sys
import tempfile
import threading
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[2]


def load_history_module():
    path = Path(__file__).resolve().parent / "test-memory-history.py"
    spec = importlib.util.spec_from_file_location("pt_memory_history_fixture", path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


mh = load_history_module()

HOST = mh.HOST
OPENER = mh.OPENER
CARD_NAME = mh.CARD_NAME
CHAT_REPLY = "PTMEMCHATREPLY"
FLOOR_MARKERS = {n: f"PTCBF{n:03d}" for n in range(1, 602)}
RANGE_SPECS = [(65, 3), (101, 5), (601, 30)]
SUFFICIENT_WINDOW = 65536
LONG_INPUT_CHARS = 100000
LONG_WINDOW = 8192
ERROR_CODE = "context_length_exceeded"


def summary_marker(start, end):
    return f"PTCBS{start}_{end}SUM"


def memory_marker(start, end):
    return f"PTCBM{start}_{end}"


class BudgetHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def handle_one_request(self):
        try:
            super().handle_one_request()
        except ConnectionResetError:
            if getattr(self, "raw_requestline", b""):
                raise

    def log_message(self, *args):
        pass

    def _json(self, status, payload):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        if self.path.split("?", 1)[0] != "/v1/models":
            self.send_error(404)
            return
        self._json(200, {"data": [{"id": "ptdev"}]})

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
        messages = mh.normalize_messages(body)
        combined = "\n".join(m["content"] for m in messages)
        is_rollup = any(token in combined for token in (
            "专业的小说与角色扮演剧情归档编辑",
            "原始对话片段",
            "请归档以下第 #",
        ))
        if is_rollup:
            match = re.search(r"第 #(\d+) ~ #(\d+) 楼", combined)
            start, end = (int(match.group(1)), int(match.group(2))) if match else (0, 0)
            content = (
                f"<chapter_card><title>PTCBT{start}_{end}</title>"
                f"<summary>{summary_marker(start, end)}</summary>"
                f"<state>PTCBS{start}_{end}STATE</state>"
                f"<hooks>PTCBH{start}_{end}</hooks>"
                f"<memories><item category=\"fact\">{memory_marker(start, end)}</item></memories>"
                "</chapter_card>"
            )
            with self.server.lock:
                self.server.records.append({
                    "rollup": True,
                    "status": 200,
                    "messages": messages,
                    "text": combined,
                })
            self._sse(content)
            return
        if self.server.fail_overflow:
            with self.server.lock:
                self.server.records.append({
                    "rollup": False,
                    "status": 400,
                    "messages": messages,
                    "text": combined,
                })
            self._json(400, {"error": {
                "message": ERROR_CODE + ": synthetic context overflow",
                "type": "invalid_request_error",
                "code": ERROR_CODE,
            }})
            return
        content = self.server.answer
        with self.server.lock:
            self.server.records.append({
                "rollup": False,
                "status": 200,
                "messages": messages,
                "text": combined,
            })
        self._sse(content)

    def _sse(self, content):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        chunks = [
            {"choices": [{"index": 0, "delta": {"role": "assistant", "content": content}, "finish_reason": None}]},
            {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
             "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}},
        ]
        for chunk in chunks:
            payload = json.dumps(chunk, ensure_ascii=False)
            self.wfile.write(f"data: {payload}\n\n".encode("utf-8"))
        self.wfile.write(b"data: [DONE]\n\n")


class BudgetServer(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), BudgetHandler)
        self.answer = CHAT_REPLY
        self.fail_overflow = False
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


def start_capture():
    server = BudgetServer()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def stop_capture(server):
    server.shutdown()
    server.server_close()


def settings_get(lab):
    return mh.api(lab, "settings")


def settings_post(lab, settings):
    return mh.api(lab, "settings", settings)


def set_context(lab, window, retry):
    current = settings_get(lab)["settings"]
    payload = dict(current)
    payload["contextWindow"] = window
    payload["contextRetry"] = retry
    resp = settings_post(lab, payload)
    got = settings_get(lab)
    return resp, got


def assistant_turns(turns):
    return [t for t in turns if t.get("role") == "assistant"]


def post_stream(lab, payload):
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    request = urllib.request.Request(
        lab.origin + "/api/chat/stream", data=data,
        headers={"Content-Type": "application/json"}, method="POST",
    )
    try:
        with OPENER.open(request, timeout=180) as response:
            status = response.status
            raw = response.read()
    except urllib.error.HTTPError as exc:
        status = exc.code
        raw = exc.read()
    events = []
    saw_sentinel = False
    for line in raw.splitlines():
        if not line.startswith(b"data: "):
            continue
        item = line[6:].strip()
        if item == b"[DONE]":
            saw_sentinel = True
            continue
        try:
            events.append(json.loads(item.decode("utf-8")))
        except Exception:
            continue
    error_texts = []
    for ev in events:
        if ev.get("type") == "error":
            error_texts.append(str(ev.get("error", "")))
    if not events and raw.strip():
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception:
            body = {}
        err = body.get("error") if isinstance(body, dict) else None
        if isinstance(err, dict):
            err = json.dumps(err, ensure_ascii=False)
        if err:
            error_texts.append(str(err))
    types = [str(ev.get("type", "")) for ev in events]
    delta_text = "".join(
        str(ev.get("delta", "")) for ev in events
        if ev.get("type") == "delta" and ev.get("delta")
    )
    error_blob = "\n".join(error_texts)
    return {
        "status": status,
        "events": events,
        "types": types,
        "terminal": types[-1] if types else f"http_{status}",
        "saw_sentinel": saw_sentinel,
        "has_error": bool(error_texts),
        "has_done_event": "done" in types,
        "error_contains_code": ERROR_CODE in error_blob,
        "has_delta": bool(delta_text),
    }


def expected_chapter_ranges(floors, rounds):
    # Manual rollup archives up to 20 floors per round while keeping at least
    # two live turns, so the final chapter may end before the nominal chunk.
    ranges = []
    start = 1
    for _ in range(rounds):
        end = min(start + 19, floors - 2)
        ranges.append((start, end))
        start = end + 1
    return ranges


def setup_session(lab, card_id, title, floors, expected_chapters):
    sid = mh.create_session(lab, card_id, title, floors)
    rounds = (floors - 1) // 20
    if rounds != expected_chapters:
        raise RuntimeError("unexpected_rollup_rounds")
    chapters = mh.rollup_chapters(lab, sid, rounds)
    ranges = [(c.get("startFloor"), c.get("endFloor")) for c in chapters]
    expected = expected_chapter_ranges(floors, rounds)
    if ranges != expected:
        raise RuntimeError("unexpected_chapter_ranges")
    return sid, expected, expected[-1][1] + 1


def probe_history(lab, capture, sid, floors, chapters, hot_start, label, check, facts):
    capture.clear()
    tag = label.upper()
    turns_before = len(mh.session_turns(lab, sid))
    text = mh.chat_probe(lab, capture, sid, tag)
    turns_after = len(mh.session_turns(lab, sid))
    records = [r for r in capture.snapshot() if not r["rollup"]]
    summary_hits = [text.count(summary_marker(start, end)) for start, end in chapters]
    hot_hits = [text.count(FLOOR_MARKERS[n]) for n in range(hot_start, floors + 1)]
    cold_raw_hits = sum(text.count(FLOOR_MARKERS[n]) for n in range(1, hot_start))
    check(label + "_single_main_request", len(records) == 1)
    check(label + "_all_chapters_injected_once",
          len(summary_hits) == len(chapters) and all(h == 1 for h in summary_hits))
    check(label + "_hot_floors_preserved",
          len(hot_hits) == floors - hot_start + 1 and all(h == 1 for h in hot_hits))
    check(label + "_stored_turns_not_deleted", turns_after == turns_before + 2)
    facts[label] = {
        "chatRequests": len(records),
        "sseTerminal": "done",
        "turnsBefore": turns_before,
        "turnsAfter": turns_after,
        "chaptersExpected": len(chapters),
        "chaptersInjectedOnce": sum(1 for h in summary_hits if h == 1),
        "hotFloorsExpected": floors - hot_start + 1,
        "hotFloorsInjectedOnce": sum(1 for h in hot_hits if h == 1),
        "archivedRawFloorHits": cold_raw_hits,
    }


def run_mode(binary, runtime, mode):
    checks = []
    facts = {}

    def check(name, ok):
        checks.append({"name": name, "ok": bool(ok)})

    mh.FLOOR_MARKERS.update(FLOOR_MARKERS)
    capture = start_capture()
    dist = ROOT / "dist"
    dist.mkdir(parents=True, exist_ok=True)
    root = Path(tempfile.mkdtemp(prefix="ptbudget-", dir=dist))
    try:
        with mh.open_fixture_db(binary, root, runtime) as lab:
            saved0 = mh.configure(lab, mode, capture.endpoint())
            effective = saved0.get("effectiveRuntimeMode")
            pi_status = saved0.get("pi") or {}
            if mode == "pi_rpc":
                check("runtime_bundled", effective == "pi_rpc" and pi_status.get("source") == "bundled"
                      and pi_status.get("available") is True)
            else:
                check("runtime_direct", effective == "direct")

            got0 = settings_get(lab)
            cfg0 = got0.get("settings", {})
            check("settings_default_unknown_window",
                  "contextWindow" in cfg0 and cfg0.get("contextWindow") == 0)
            check("settings_default_retry_off",
                  "contextRetry" in cfg0 and cfg0.get("contextRetry") is False)
            check("settings_hide_secret_keep_flag",
                  cfg0.get("hasApiKey") is True and not cfg0.get("apiKey"))

            posted0 = settings_post(lab, cfg0)
            got_after_post = settings_get(lab)
            cfg_after_post = got_after_post.get("settings", {})
            check("settings_get_post_same_scope",
                  posted0.get("effectiveRuntimeMode") == effective
                  and got_after_post.get("effectiveRuntimeMode") == effective
                  and cfg_after_post.get("contextWindow") == 0
                  and cfg_after_post.get("contextRetry") is False
                  and cfg_after_post.get("hasApiKey") is True
                  and not cfg_after_post.get("apiKey"))

            resp_1024, got_1024 = set_context(lab, 1024, True)
            cfg_1024 = got_1024.get("settings", {})
            check("settings_roundtrip_boundary_window_and_retry_on",
                  resp_1024.get("settings", {}).get("contextWindow") == 1024
                  and resp_1024.get("settings", {}).get("contextRetry") is True
                  and cfg_1024.get("contextWindow") == 1024
                  and cfg_1024.get("contextRetry") is True
                  and cfg_1024.get("hasApiKey") is True
                  and got_1024.get("effectiveRuntimeMode") == effective)

            _, got_8192 = set_context(lab, LONG_WINDOW, False)
            cfg_8192 = got_8192.get("settings", {})
            check("settings_roundtrip_window_retry_off",
                  cfg_8192.get("contextWindow") == LONG_WINDOW
                  and cfg_8192.get("contextRetry") is False
                  and cfg_8192.get("hasApiKey") is True)
            facts["settings"] = {
                "defaultContextWindow": cfg0.get("contextWindow"),
                "defaultContextRetry": cfg0.get("contextRetry"),
                "sameScopeCredentialPreserved": cfg_after_post.get("hasApiKey") is True,
                "window1024Retry": cfg_1024.get("contextRetry"),
                "window8192Retry": cfg_8192.get("contextRetry"),
                "effectiveRuntimeMode": got_8192.get("effectiveRuntimeMode"),
            }

            card_id = mh.make_card(lab)
            sessions = {}
            for floors, chapter_count in RANGE_SPECS:
                sid, chapters, hot_start = setup_session(
                    lab, card_id, f"上下文预算{floors}楼合成回归", floors, chapter_count)
                sessions[floors] = (sid, chapters, hot_start)
                check(f"history_setup_{floors}", True)

            _, got_unknown = set_context(lab, 0, False)
            check("history_unknown_window_saved",
                  got_unknown.get("settings", {}).get("contextWindow") == 0
                  and got_unknown.get("settings", {}).get("contextRetry") is False)
            for floors, _ in RANGE_SPECS:
                sid, chapters, hot_start = sessions[floors]
                probe_history(lab, capture, sid, floors, chapters, hot_start,
                              f"unknown_{floors}", check, facts)

            _, got_known = set_context(lab, SUFFICIENT_WINDOW, False)
            check("history_sufficient_window_saved",
                  got_known.get("settings", {}).get("contextWindow") == SUFFICIENT_WINDOW
                  and got_known.get("settings", {}).get("contextRetry") is False)
            for floors, _ in RANGE_SPECS:
                sid, chapters, hot_start = sessions[floors]
                probe_history(lab, capture, sid, floors, chapters, hot_start,
                              f"sufficient_{floors}", check, facts)

            # No chapter has ever replaced a floor here. Never silently keep only
            # the newest hot window, even when a smaller request could fit.
            whole = mh.create_session(lab, card_id, "连续601楼未归档", 601)
            probe_history(lab, capture, whole, 601, [], 1, "continuous_601", check, facts)
            _, got_long = set_context(lab, LONG_WINDOW, False)
            check("overflow_window_8192_saved",
                  got_long.get("settings", {}).get("contextWindow") == LONG_WINDOW
                  and got_long.get("settings", {}).get("contextRetry") is False)

            capture.clear()
            denied = post_stream(lab, {"sessionId": whole, "content": "PTCONTINUOUS"})
            check("continuous_overflow_no_truncation", denied["has_error"] and denied["error_contains_code"]
                  and not capture.snapshot() and "context_budget" in denied["types"])
            facts["continuousDenied"] = {"requests": len(capture.snapshot()), "sse": denied["types"]}
            sid_long = mh.create_session(lab, card_id, "单条超长本地拦截", 3)
            before_long = mh.session_turns(lab, sid_long)
            capture.clear()
            long_res = post_stream(lab, {
                "sessionId": sid_long,
                "content": "PTCBLONGOVERFLOW" + "汉" * LONG_INPUT_CHARS + " 请继续。",
            })
            after_long = mh.session_turns(lab, sid_long)
            long_records = [r for r in capture.snapshot() if not r["rollup"]]
            check("long_input_local_error_reported",
                  long_res["has_error"] and long_res["error_contains_code"])
            check("long_input_no_main_request", len(long_records) == 0)
            check("long_input_not_done", not long_res["has_done_event"])
            check("long_input_no_partial_reply",
                  not long_res["has_delta"]
                  and len(assistant_turns(after_long)) == len(assistant_turns(before_long)))
            facts["localOverflow"] = {
                "window": LONG_WINDOW,
                "inputHanChars": LONG_INPUT_CHARS,
                "chatRequests": len(long_records),
                "httpStatus": long_res["status"],
                "sseTypes": long_res["types"],
                "errorCodeReported": long_res["error_contains_code"],
                "assistantTurnsBefore": len(assistant_turns(before_long)),
                "assistantTurnsAfter": len(assistant_turns(after_long)),
                "userTurnsBefore": sum(1 for t in before_long if t.get("role") == "user"),
                "userTurnsAfter": sum(1 for t in after_long if t.get("role") == "user"),
            }

            sid_overflow = mh.create_session(lab, card_id, "上游超窗400关闭重试", 3)
            before_overflow = mh.session_turns(lab, sid_overflow)
            capture.clear()
            capture.fail_overflow = True
            try:
                overflow_res = post_stream(lab, {
                    "sessionId": sid_overflow,
                    "content": "PTCBUPSTREAM400 请继续。",
                })
            finally:
                capture.fail_overflow = False
            after_overflow = mh.session_turns(lab, sid_overflow)
            overflow_records = [r for r in capture.snapshot() if not r["rollup"]]
            check("upstream_400_retry_off_single_request",
                  len(overflow_records) == 1 and overflow_records[0].get("status") == 400)
            check("upstream_400_error_reported_not_done",
                  overflow_res["has_error"] and overflow_res["error_contains_code"]
                  and not overflow_res["has_done_event"])
            check("upstream_400_no_partial_reply",
                  not overflow_res["has_delta"]
                  and len(assistant_turns(after_overflow)) == len(assistant_turns(before_overflow)))
            facts["upstream400"] = {
                "contextRetry": False,
                "chatRequests": len(overflow_records),
                "upstreamStatuses": [r.get("status") for r in overflow_records],
                "httpStatus": overflow_res["status"],
                "sseTypes": overflow_res["types"],
                "errorCodeReported": overflow_res["error_contains_code"],
                "assistantTurnsBefore": len(assistant_turns(before_overflow)),
                "assistantTurnsAfter": len(assistant_turns(after_overflow)),
                "userTurnsBefore": sum(1 for t in before_overflow if t.get("role") == "user"),
                "userTurnsAfter": sum(1 for t in after_overflow if t.get("role") == "user"),
            }
    finally:
        stop_capture(capture)
        shutil.rmtree(root, ignore_errors=True)

    red = [c["name"] for c in checks if not c["ok"]]
    return {
        "mode": mode,
        "ok": not red,
        "red": red,
        "facts": facts,
    }


def resolve_runtime(raw):
    if not raw:
        return None
    path = Path(raw).resolve()
    if not path.is_dir():
        raise RuntimeError("runtime_dir_missing")
    return path


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="isolated pi-tavern exe; builds temp exe when omitted")
    parser.add_argument("--runtime", default="", help="bundled Pi runtime dir; enables real pi_rpc run")
    args = parser.parse_args()

    try:
        runtime = resolve_runtime(args.runtime)
    except Exception:
        print(json.dumps({"ok": False, "error": "runtime_dir_missing"}, separators=(",", ":")))
        return 2

    modes = ["direct"] + (["pi_rpc"] if runtime is not None else [])
    paths = []
    try:
        with mh.resolve_binary(args.binary) as binary:
            for mode in modes:
                try:
                    paths.append(run_mode(binary, runtime, mode))
                except Exception as exc:
                    paths.append({
                        "mode": mode,
                        "ok": False,
                        "red": ["runtime_error"],
                        "error": type(exc).__name__,
                    })
    except Exception as exc:
        print(json.dumps({"ok": False, "error": type(exc).__name__}, separators=(",", ":")))
        return 2

    ok = bool(paths) and all(p.get("ok") for p in paths) and len(paths) == len(modes)
    print(json.dumps({"ok": ok, "paths": paths}, ensure_ascii=False, separators=(",", ":")))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
