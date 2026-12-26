#!/usr/bin/env python3
"""Loopback regression for contiguous chapter coverage and cross-session memories.

Uses an isolated scripts/ptdev Lab exe and a loopback synthetic OpenAI-compatible
server so only markers emitted by the test are compared. No personal Pi config,
real cards, real chats, credentials or non-loopback endpoints are touched.
"""
import argparse
from contextlib import ExitStack, contextmanager
import http.server
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
import tempfile
import threading
import urllib.request

from ptdev import lab as labmod

HOST = labmod.HOST
ROOT = labmod.ROOT
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
CARD_NAME = "合成咖啡馆"
CHAPTER_RANGES = {(1, 20): 1, (21, 40): 2, (41, 60): 3}
FLOOR_MARKERS = {n: f"PTMEMF{n:03d}" for n in range(1, 66)}
SUM_MARKERS = {1: "PTMEMC1SUM", 2: "PTMEMC2SUM", 3: "PTMEMC3SUM"}
MEM_MARKERS = {1: "PTMEMM1SAME", 2: "PTMEMM2SAME", 3: "PTMEMM3SAME"}
EDIT_TAG = "PTMEMEDTAG"
EDIT_KEY = "PTMEMEDKEY"
EDIT_SUM = {1: "PTMEMEDC1SUM", 2: "PTMEMEDC2SUM", 3: "PTMEMEDC3SUM"}
# Recall by whole keyword, not by a substring of an unrelated identifier.
EDIT_MEM = {i: f"{EDIT_KEY} M{i}" for i in (1, 2, 3)}
EDIT_SOURCE_TEXT = "PTMEMEDSOURCEEDIT 第20楼已由源局改写。"
EDIT_BRANCH_TEXT = "PTMEMEDBRANCHEDIT 第20楼已由分支改写。"


def flatten_text(value):
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return "\n".join(flatten_text(item) for item in value)
    if isinstance(value, dict):
        for key in ("text", "content", "value"):
            if key in value:
                return flatten_text(value[key])
    return ""


def normalize_messages(body):
    raw = body.get("messages")
    if not isinstance(raw, list):
        raw = []
    messages = []
    for item in raw:
        if not isinstance(item, dict):
            continue
        messages.append({
            "role": str(item.get("role", "")),
            "content": flatten_text(item.get("content")),
        })
    return messages


class CaptureHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def handle_one_request(self):
        # A runtime availability probe can disconnect before sending HTTP.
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
        messages = normalize_messages(body)
        combined = "\n".join(m["content"] for m in messages)
        is_rollup = any(token in combined for token in (
            "专业的小说与角色扮演剧情归档编辑",
            "原始对话片段",
            "请归档以下第 #",
        ))
        if is_rollup:
            match = re.search(r"第 #(\d+) ~ #(\d+) 楼", combined)
            start, end = (int(match.group(1)), int(match.group(2))) if match else (0, 0)
            idx = CHAPTER_RANGES.get((start, end), 0)
            if EDIT_TAG in combined:
                content = (
                    f"<chapter_card><title>PTMEMEDC{idx}TITLE</title>"
                    f"<summary>{EDIT_SUM.get(idx, '')}</summary>"
                    f"<state>PTMEMEDC{idx}STATE</state>"
                    f"<hooks>PTMEMEDC{idx}HOOK</hooks>"
                    f"<memories><item category=\"fact\">{EDIT_MEM.get(idx, '')}</item></memories>"
                    "</chapter_card>"
                )
            else:
                content = (
                    f"<chapter_card><title>PTMEMC{idx}TITLE</title>"
                    f"<summary>PTMEMC{idx}SUM</summary>"
                    f"<state>PTMEMC{idx}STATE</state>"
                    f"<hooks>PTMEMC{idx}HOOK</hooks>"
                    f"<memories><item category=\"fact\">PTMEMM{idx}SAME</item></memories>"
                    "</chapter_card>"
                )
        else:
            content = self.server.answer
        with self.server.lock:
            self.server.records.append({
                "rollup": is_rollup,
                "messages": messages,
                "text": combined,
            })
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        chunks = [
            {"choices": [{"index": 0, "delta": {"role": "assistant", "content": content}, "finish_reason": None}]},
            {"choices": [{"index": 0, "delta": {}, "finish_reason": self.server.finish}],
             "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}},
        ]
        for chunk in chunks:
            payload = json.dumps(chunk, ensure_ascii=False)
            self.wfile.write(f"data: {payload}\n\n".encode("utf-8"))
        self.wfile.write(b"data: [DONE]\n\n")


class CaptureServer(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), CaptureHandler)
        self.answer = "PTMEMCHATREPLY"
        self.finish = "stop"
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


def http_raw(lab, path, data=None, method=None, timeout=120):
    payload = None
    headers = {}
    if data is not None:
        payload = data if isinstance(data, bytes) else json.dumps(data, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json"
    request = urllib.request.Request(lab.origin + "/api/" + path, data=payload, headers=headers, method=method)
    with OPENER.open(request, timeout=timeout) as response:
        return response.read()


def api(lab, path, data=None, method=None, timeout=60):
    raw = http_raw(lab, path, data=data, method=method, timeout=timeout)
    return json.loads(raw.decode("utf-8")) if raw else {}


@contextmanager
def capture_server():
    server = CaptureServer()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server
    finally:
        server.shutdown()
        server.server_close()


def configure(lab, mode, endpoint):
    payload = {
        "runtimeMode": mode,
        "runtimePolicyVersion": 1,
        "runtimeSource": "bundled" if mode == "pi_rpc" else "auto",
        "providerType": "openai",
        "apiKey": "fixture-only",
        "baseUrl": endpoint + "/v1",
        "defaultModel": "ptdev",
        "models": ["ptdev"],
        "userName": "Tester",
        "magicContextEnabled": True,
        "hotWindowTurns": 30,
        "rollupChunkTurns": 20,
        "cacheTtlSeconds": 3600,
    }
    return api(lab, "settings", payload)


def make_card(lab):
    cards_dir = lab.tmp / "data" / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    card = {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": CARD_NAME,
            "description": "本机回环回归使用的普通合成咖啡馆角色，无脚本、世界书或 MVU。",
            "first_mes": FLOOR_MARKERS[1] + " 欢迎光临合成咖啡馆。",
            "creator": "ptdev",
        },
    }
    (cards_dir / "synthetic-cafe.json").write_text(json.dumps(card, ensure_ascii=False), encoding="utf-8")
    api(lab, "cards/scan", {"dir": str(cards_dir)})
    cards = api(lab, "cards").get("cards", [])
    found = next((c for c in cards if c.get("name") == CARD_NAME), None)
    if not found:
        raise RuntimeError("synthetic_card_missing")
    return found["id"]


def create_session(lab, card_id, title, floors, temporary=False, tag=""):
    result = api(lab, "sessions", {
        "cardId": card_id,
        "title": title,
        "greetingIndex": 0,
        "ephemeral": temporary,
    })
    sid = result["session"]["id"]
    if len(result.get("turns", [])) != 1:
        raise RuntimeError("unexpected_greeting_turns")
    for floor in range(2, floors + 1):
        role = "user" if floor % 2 == 0 else "assistant"
        api(lab, "sessions/turn", {
            "sessionId": sid,
            "role": role,
            "content": FLOOR_MARKERS[floor] + (f" {tag}" if tag else "") + " 合成咖啡馆剧情推进。",
        })
    return sid


def rollup_chapters(lab, sid, rounds):
    for _ in range(rounds):
        api(lab, "sessions/chapters/rollup", {"sessionId": sid}, timeout=180)
    return api(lab, "sessions/chapters?id=" + sid).get("chapters", [])


def verify_stream(raw, terminal):
    events = [line[6:].strip() for line in raw.splitlines() if line.startswith(b"data: ")]
    if not events or events[-1] != b"[DONE]":
        raise RuntimeError("missing_sse_terminator")
    types = [json.loads(event)["type"] for event in events[:-1]]
    if not types or types[-1] != terminal or types.count("done") + types.count("error") != 1:
        raise RuntimeError("chat_not_committed")


def chat_probe(lab, capture, sid, tag, extra=""):
    capture.clear()
    marker = f"PTMEMPROBE{tag}"
    content = marker + (" " + extra if extra else "") + " 请继续。"
    raw = http_raw(lab, "chat/stream", {"sessionId": sid, "content": content}, timeout=180)
    verify_stream(raw, "done")
    turns = api(lab, "sessions/detail?id=" + sid)["turns"]
    if (turns[-1]["role"] != "assistant" or turns[-1]["content"] != "PTMEMCHATREPLY"
            or marker not in turns[-2]["content"]):
        raise RuntimeError("reply_not_saved")
    snapshot = capture.snapshot()
    hits = [r for r in snapshot if not r["rollup"] and marker in r["text"]]
    if len(hits) != 1:
        raise RuntimeError("unexpected_request_count")
    return hits[0]["text"]


def count(text, marker):
    return text.count(marker)


def summary_counts(text):
    return [count(text, SUM_MARKERS[i]) for i in (1, 2, 3)]


def raw_41_60_present(text):
    return sum(1 for floor in range(41, 61) if count(text, FLOOR_MARKERS[floor]) == 1)


def memories_by_marker(lab, sid, markers=MEM_MARKERS):
    data = api(lab, f"memories?sessionId={sid}&limit=100").get("memories", [])
    by_marker = {}
    for marker in markers.values():
        by_marker[marker] = [m for m in data if m.get("content") == marker]
    return data, by_marker


def session_turns(lab, sid):
    return api(lab, "sessions/detail?id=" + sid)["turns"]


def chapter_ranges(lab, sid):
    chapters = api(lab, "sessions/chapters?id=" + sid).get("chapters", [])
    return [(c.get("startFloor"), c.get("endFloor")) for c in chapters]


def edit_floor(lab, sid, floor, content):
    turn = session_turns(lab, sid)[floor - 1]
    updated = api(lab, "turns", {"id": turn["id"], "content": content}, method="PUT")
    if (updated.get("turn") or {}).get("content") != content:
        raise RuntimeError("turn_edit_not_saved")
    return turn["id"]


def run_mode(binary, runtime, mode):
    checks = []
    facts = {}

    def check(name, ok):
        checks.append({"name": name, "ok": bool(ok)})

    with capture_server() as capture, ExitStack() as outer, ExitStack() as lab_stack:
        root = Path(outer.enter_context(tempfile.TemporaryDirectory(prefix="ptmem-")))
        lab = lab_stack.enter_context(open_fixture_db(binary, root, runtime))
        saved = configure(lab, mode, capture.endpoint())
        effective = saved.get("effectiveRuntimeMode")
        pi_status = saved.get("pi") or {}
        if mode == "pi_rpc":
            check("runtime_bundled", effective == "pi_rpc" and pi_status.get("source") == "bundled"
                  and pi_status.get("available") is True)
        else:
            check("runtime_direct", effective == "direct")

        card_id = make_card(lab)
        sid_a = create_session(lab, card_id, "合成咖啡馆主线回归", 65)
        chapters = rollup_chapters(lab, sid_a, 3)
        ranges = [(c.get("startFloor"), c.get("endFloor")) for c in chapters]
        check("rollup_three_chapters", ranges == [(1, 20), (21, 40), (41, 60)])

        sid_b = create_session(lab, card_id, "合成咖啡馆同文记忆回归", 25)
        rollup_chapters(lab, sid_b, 1)

        a_all, a_mem = memories_by_marker(lab, sid_a)
        b_all, b_mem = memories_by_marker(lab, sid_b)
        check("memory_persisted_both_sessions",
              all(len(a_mem[MEM_MARKERS[i]]) == 1 for i in (1, 2, 3))
              and len(b_mem[MEM_MARKERS[1]]) == 1)

        a_m1_ids = [m["id"] for m in a_mem[MEM_MARKERS[1]]]
        a_m2_ids = [m["id"] for m in a_mem[MEM_MARKERS[2]]]
        a_m3_ids = [m["id"] for m in a_mem[MEM_MARKERS[3]]]
        b_m1_ids = [m["id"] for m in b_mem[MEM_MARKERS[1]]]
        a_ids = {m["id"] for m in a_all}
        b_ids = {m["id"] for m in b_all}
        check("memory_ids_disjoint",
              len(a_m1_ids) == 1 and len(b_m1_ids) == 1
              and a_m1_ids[0] != b_m1_ids[0]
              and not (a_ids & b_ids))

        for mid in sorted(b_ids):
            api(lab, f"memories?sessionId={sid_b}&id={mid}", method="DELETE")
        _, a_after = memories_by_marker(lab, sid_a)
        _, b_after = memories_by_marker(lab, sid_b)
        a_after_ids = [m["id"] for m in a_after[MEM_MARKERS[1]]]
        check("memory_a_survives_delete_b",
              len(a_after_ids) == 1 and a_after_ids == a_m1_ids
              and len(b_after[MEM_MARKERS[1]]) == 0)

        probe1 = chat_probe(lab, capture, sid_a, "P1")
        s1 = summary_counts(probe1)
        raw25_1 = count(probe1, FLOOR_MARKERS[25])
        raw41_1 = raw_41_60_present(probe1)
        check("all_chapters_injected", s1 == [1, 1, 1])
        facts["probe1"] = s1 + [raw25_1, raw41_1]

        ch2 = next((c for c in chapters if c.get("startFloor") == 21), None)
        if ch2 is None:
            raise RuntimeError("chapter_two_missing")
        ch2_payload = {
            "sessionId": sid_a,
            "chapterId": ch2["id"],
            "title": ch2.get("title", ""),
            "summary": ch2.get("summary", ""),
            "stateNote": ch2.get("stateNote", ""),
            "hooks": ch2.get("hooks", ""),
            "pinned": False,
        }
        api(lab, "sessions/chapters/update", ch2_payload)
        a_disabled_all, a_disabled_mem = memories_by_marker(lab, sid_a)
        check("disable_ch2_keeps_memories",
              all(len(a_disabled_mem[MEM_MARKERS[i]]) == 1 for i in (1, 2, 3))
              and a_disabled_all == a_all)
        probe2 = chat_probe(lab, capture, sid_a, "P2")
        s2 = summary_counts(probe2)
        raw25_2 = count(probe2, FLOOR_MARKERS[25])
        raw41_2 = raw_41_60_present(probe2)
        check("disable_ch2_restores_raw25", raw25_2 == 1)
        check("disable_ch2_restores_raw41_60", raw41_2 == 20)
        check("disable_ch2_no_duplicate_summary",
              all(x <= 1 for x in s2) and s2[1] == 0 and s2[2] == 0)
        check("gap2_whole_suffix", s2 == [1, 0, 0] and all(
            count(probe2, FLOOR_MARKERS[i]) == 1 for i in range(21, 61)))
        facts["probe2"] = s2 + [raw25_2, raw41_2]

        ch2_payload["pinned"] = True
        api(lab, "sessions/chapters/update", ch2_payload)
        api(lab, "sessions/chapters/delete", {"sessionId": sid_a, "chapterId": ch2["id"]})
        a_del_all, a_del_mem = memories_by_marker(lab, sid_a)
        expected_remaining = [m for m in a_all if m["id"] not in a_m2_ids]
        check("delete_ch2_removes_derived_memory",
              len(a_del_mem[MEM_MARKERS[2]]) == 0
              and [m["id"] for m in a_del_mem[MEM_MARKERS[1]]] == a_m1_ids
              and [m["id"] for m in a_del_mem[MEM_MARKERS[3]]] == a_m3_ids
              and a_del_all == expected_remaining)
        probe3 = chat_probe(lab, capture, sid_a, "P3")
        s3 = summary_counts(probe3)
        raw25_3 = count(probe3, FLOOR_MARKERS[25])
        raw41_3 = raw_41_60_present(probe3)
        check("delete_ch2_restores_raw25", raw25_3 == 1)
        check("delete_ch2_restores_raw41_60", raw41_3 == 20)
        check("delete_ch2_no_duplicate_summary",
              all(x <= 1 for x in s3) and s3[1] == 0 and s3[2] == 0)
        check("gap3_whole_suffix", s3 == [1, 0, 0] and all(
            count(probe3, FLOOR_MARKERS[i]) == 1 for i in range(21, 61)))
        facts["probe3"] = s3 + [raw25_3, raw41_3]
        temp = create_session(lab, card_id, "无痕", 25, temporary=True)
        rollup_chapters(lab, temp, 1)
        first = chat_probe(lab, capture, temp, "TEMP")
        check("temporary_archive", summary_counts(first) == [1, 0, 0])
        check("temporary_no_formal_memories", memories_by_marker(lab, temp)[0] == [])
        check("formal_intact", memories_by_marker(lab, sid_a)[0] == expected_remaining)
        for sid, title in ((sid_a, "formal"), (temp, "temporary")):
            def history():
                return api(lab, "sessions/detail?id=" + sid)["turns"]

            before = history()
            for terminal, reason in (("error", "length"), ("done", "stop")):
                capture.answer, capture.finish = "PTMEMREGEN" + terminal, reason
                capture.clear()
                raw = http_raw(lab, "chat/stream", {"sessionId": sid, "regenerate": True}, timeout=180)
                verify_stream(raw, terminal)
                after = history()
                records = capture.snapshot()
                check(title + "_regen_payload_" + terminal,
                      len(records) == 1 and summary_counts(records[0]["text"]) == [1, 0, 0])
                if terminal == "error":
                    check(title + "_regen_failure", after == before)
                else:
                    check(title + "_regen_success", after[:-1] == before[:-1]
                          and after[-1]["id"] == before[-1]["id"] and after[-1]["content"] == capture.answer)
        capture.answer, capture.finish = "PTMEMCHATREPLY", "stop"
        sid_edit = create_session(lab, card_id, "合成咖啡馆编辑独立回归", 65, tag=EDIT_TAG)
        edit_chapters = rollup_chapters(lab, sid_edit, 3)
        edit_ranges = [(c.get("startFloor"), c.get("endFloor")) for c in edit_chapters]
        check("edit_session_three_chapters", edit_ranges == [(1, 20), (21, 40), (41, 60)])
        _, edit_mem = memories_by_marker(lab, sid_edit, EDIT_MEM)
        edit_mem_ids = {i: [m["id"] for m in edit_mem[EDIT_MEM[i]]] for i in (1, 2, 3)}
        check("edit_session_distinct_memories",
              all(len(edit_mem_ids[i]) == 1 for i in (1, 2, 3))
              and len({edit_mem_ids[1][0], edit_mem_ids[2][0], edit_mem_ids[3][0]}) == 3)

        edit_turns = session_turns(lab, sid_edit)
        fork_resp = api(lab, "sessions/fork", {
            "sessionId": sid_edit,
            "upToTurnId": edit_turns[-1]["id"],
        })
        sid_branch = fork_resp["session"]["id"]
        check("branch_forked", sid_branch != sid_edit and len(fork_resp.get("turns", [])) == 65)
        _, branch_mem = memories_by_marker(lab, sid_branch, EDIT_MEM)
        branch_mem_ids = {i: [m["id"] for m in branch_mem[EDIT_MEM[i]]] for i in (1, 2, 3)}
        check("branch_inherits_chapters_and_memories",
              chapter_ranges(lab, sid_branch) == [(1, 20), (21, 40), (41, 60)]
              and all(len(branch_mem_ids[i]) == 1 for i in (1, 2, 3))
              and all(branch_mem_ids[i][0] != edit_mem_ids[i][0] for i in (1, 2, 3)))
        branch_base = chat_probe(lab, capture, sid_branch, "EDITBR0", extra=EDIT_KEY)
        check("branch_before_edit_has_all_chapters_and_memories",
              all(count(branch_base, EDIT_SUM[i]) == 1 for i in (1, 2, 3))
              and all(count(branch_base, EDIT_MEM[i]) == 1 for i in (1, 2, 3)))

        edit_floor(lab, sid_edit, 20, EDIT_SOURCE_TEXT)
        check("edit_floor_removes_first_chapter",
              not any(start <= 20 <= end for start, end in chapter_ranges(lab, sid_edit)))
        _, src_after_edit = memories_by_marker(lab, sid_edit, EDIT_MEM)
        check("edit_floor_keeps_ch2_ch3_memories",
              len(src_after_edit[EDIT_MEM[1]]) == 0
              and [m["id"] for m in src_after_edit[EDIT_MEM[2]]] == edit_mem_ids[2]
              and [m["id"] for m in src_after_edit[EDIT_MEM[3]]] == edit_mem_ids[3])
        _, branch_after_source_edit = memories_by_marker(lab, sid_branch, EDIT_MEM)
        check("source_edit_does_not_touch_branch",
              chapter_ranges(lab, sid_branch) == [(1, 20), (21, 40), (41, 60)]
              and all([m["id"] for m in branch_after_source_edit[EDIT_MEM[i]]] == branch_mem_ids[i]
                      for i in (1, 2, 3)))
        source_probe = chat_probe(lab, capture, sid_edit, "EDITSRC", extra=EDIT_KEY)
        check("source_edit_upstream_new_text",
              count(source_probe, EDIT_SOURCE_TEXT) == 1
              and count(source_probe, FLOOR_MARKERS[20]) == 0
              and count(source_probe, EDIT_BRANCH_TEXT) == 0
              and all(count(source_probe, FLOOR_MARKERS[f]) == 1
                      for f in range(1, 61) if f != 20))
        check("source_edit_upstream_no_ch1_summary_or_memory",
              count(source_probe, EDIT_SUM[1]) == 0
              and count(source_probe, EDIT_MEM[1]) == 0
              and all(count(source_probe, EDIT_MEM[i]) == 1 for i in (2, 3)))
        facts["edit_source"] = {
            "summaries": [count(source_probe, EDIT_SUM[i]) for i in (1, 2, 3)],
            "memories": [count(source_probe, EDIT_MEM[i]) for i in (1, 2, 3)],
            "old_floor": count(source_probe, FLOOR_MARKERS[20]),
            "new_text": count(source_probe, EDIT_SOURCE_TEXT),
        }

        _, src_before_branch_edit = memories_by_marker(lab, sid_edit, EDIT_MEM)
        src_before_branch_ids = {i: [m["id"] for m in src_before_branch_edit[EDIT_MEM[i]]] for i in (1, 2, 3)}
        edit_floor(lab, sid_branch, 20, EDIT_BRANCH_TEXT)
        check("branch_edit_removes_branch_first_chapter",
              not any(start <= 20 <= end for start, end in chapter_ranges(lab, sid_branch)))
        _, branch_after_edit = memories_by_marker(lab, sid_branch, EDIT_MEM)
        check("branch_edit_keeps_branch_ch2_ch3_memories",
              len(branch_after_edit[EDIT_MEM[1]]) == 0
              and [m["id"] for m in branch_after_edit[EDIT_MEM[2]]] == branch_mem_ids[2]
              and [m["id"] for m in branch_after_edit[EDIT_MEM[3]]] == branch_mem_ids[3])
        _, src_after_branch_edit = memories_by_marker(lab, sid_edit, EDIT_MEM)
        src_after_branch_ids = {i: [m["id"] for m in src_after_branch_edit[EDIT_MEM[i]]] for i in (1, 2, 3)}
        check("branch_edit_does_not_touch_source",
              src_after_branch_ids == src_before_branch_ids
              and len(src_after_branch_ids[1]) == 0
              and src_after_branch_ids[2] == edit_mem_ids[2]
              and src_after_branch_ids[3] == edit_mem_ids[3])
        branch_probe = chat_probe(lab, capture, sid_branch, "EDITBR", extra=EDIT_KEY)
        check("branch_edit_upstream_isolated",
              count(branch_probe, EDIT_BRANCH_TEXT) == 1
              and count(branch_probe, EDIT_SOURCE_TEXT) == 0
              and count(branch_probe, FLOOR_MARKERS[20]) == 0
              and count(branch_probe, EDIT_SUM[1]) == 0
              and count(branch_probe, EDIT_MEM[1]) == 0
              and all(count(branch_probe, EDIT_MEM[i]) == 1 for i in (2, 3)))
        source_probe_after_branch = chat_probe(lab, capture, sid_edit, "EDITSRC2", extra=EDIT_KEY)
        check("source_probe_after_branch_edit_isolated",
              count(source_probe_after_branch, EDIT_SOURCE_TEXT) == 1
              and count(source_probe_after_branch, EDIT_BRANCH_TEXT) == 0
              and count(source_probe_after_branch, EDIT_SUM[1]) == 0
              and count(source_probe_after_branch, EDIT_MEM[1]) == 0
              and all(count(source_probe_after_branch, EDIT_MEM[i]) == 1 for i in (2, 3)))
        facts["edit_branch"] = {
            "summaries": [count(branch_probe, EDIT_SUM[i]) for i in (1, 2, 3)],
            "memories": [count(branch_probe, EDIT_MEM[i]) for i in (1, 2, 3)],
            "source_leak": count(branch_probe, EDIT_SOURCE_TEXT),
            "new_text": count(branch_probe, EDIT_BRANCH_TEXT),
        }
        facts["memories"] = {
            "a": len(a_all),
            "b": len(b_all),
            "a_m1": len(a_mem[MEM_MARKERS[1]]),
            "b_m1": len(b_mem[MEM_MARKERS[1]]),
            "a_after": len(a_after[MEM_MARKERS[1]]),
        }

        lab_stack.close()
        lab = lab_stack.enter_context(open_fixture_db(binary, root, runtime))
        a_restart_all, a_restart_mem = memories_by_marker(lab, sid_a)
        check("restart_formal_memories",
              a_restart_all == expected_remaining
              and len(a_restart_mem[MEM_MARKERS[2]]) == 0
              and [m["id"] for m in a_restart_mem[MEM_MARKERS[1]]] == a_m1_ids
              and [m["id"] for m in a_restart_mem[MEM_MARKERS[3]]] == a_m3_ids)
        _, edit_restart_mem = memories_by_marker(lab, sid_edit, EDIT_MEM)
        check("restart_edit_memories",
              len(edit_restart_mem[EDIT_MEM[1]]) == 0
              and [m["id"] for m in edit_restart_mem[EDIT_MEM[2]]] == edit_mem_ids[2]
              and [m["id"] for m in edit_restart_mem[EDIT_MEM[3]]] == edit_mem_ids[3])
        check("restart_edit_chapters",
              not any(start <= 20 <= end for start, end in chapter_ranges(lab, sid_edit)))
        restart_source_probe = chat_probe(lab, capture, sid_edit, "EDITRST", extra=EDIT_KEY)
        check("restart_edit_upstream_consistent",
              count(restart_source_probe, EDIT_SOURCE_TEXT) == 1
              and count(restart_source_probe, FLOOR_MARKERS[20]) == 0
              and count(restart_source_probe, EDIT_SUM[1]) == 0
              and count(restart_source_probe, EDIT_MEM[1]) == 0
              and all(count(restart_source_probe, EDIT_MEM[i]) == 1 for i in (2, 3)))
        _, branch_restart_mem = memories_by_marker(lab, sid_branch, EDIT_MEM)
        check("restart_branch_memories",
              len(branch_restart_mem[EDIT_MEM[1]]) == 0
              and [m["id"] for m in branch_restart_mem[EDIT_MEM[2]]] == branch_mem_ids[2]
              and [m["id"] for m in branch_restart_mem[EDIT_MEM[3]]] == branch_mem_ids[3])
        restart_branch_probe = chat_probe(lab, capture, sid_branch, "EDITBRRST", extra=EDIT_KEY)
        check("restart_branch_upstream_consistent",
              count(restart_branch_probe, EDIT_BRANCH_TEXT) == 1
              and count(restart_branch_probe, EDIT_SOURCE_TEXT) == 0
              and count(restart_branch_probe, EDIT_SUM[1]) == 0
              and count(restart_branch_probe, EDIT_MEM[1]) == 0
              and all(count(restart_branch_probe, EDIT_MEM[i]) == 1 for i in (2, 3)))

    red = [c["name"] for c in checks if not c["ok"]]
    return {
        "mode": mode,
        "ok": not red,
        "red": red,
        "facts": facts,
    }


@contextmanager
def open_fixture_db(binary, root, runtime=None):
    # Each process opens the same disposable database, without starting a browser.
    lab = labmod.Lab(binary)
    lab.tmp = root
    lab.env = labmod.isolation_env(root)
    if runtime is not None:
        lab.env["PI_TAVERN_PI_RUNTIME"] = str(runtime)
    port = labmod.free_port()
    lab.origin = f"http://{HOST}:{port}"
    with lab.stack:
        lab.proc = lab.launch(lab.binary, "--data-dir", root / "data", "--web", f"{HOST}:{port}")
        labmod.wait_for(lab.proc, lambda: labmod.owns_port(lab.proc, port), "missing fixture server")
        yield lab


def verify_reopen(previous, current):
    with tempfile.TemporaryDirectory(prefix="ptmem-reopen-") as tmp, capture_server() as capture:
        root = Path(tmp)
        rows = {}
        for exe, title in ((previous, "旧局"), (current, "新局")):
            with open_fixture_db(exe, root) as lab:
                if not rows:
                    configure(lab, "direct", capture.endpoint())
                    card = make_card(lab)
                sid = create_session(lab, card, title, 25)
                rollup_chapters(lab, sid, 1)
                saved = memories_by_marker(lab, sid)[0]
                if len(saved) != 1 or saved[0]["content"] != MEM_MARKERS[1]:
                    raise RuntimeError("missing_memory")
                rows[sid] = saved
        if len({items[0]["id"] for items in rows.values()}) != 2:
            raise RuntimeError("old_source_reused")
        initial = dict(history=None, canUndo=False, revision=0, hidden=False, locked=False)
        revision = None
        for step, exe in enumerate((current, previous, current)):
            with open_fixture_db(exe, root) as lab:
                for sid, expected in rows.items():
                    actual = memories_by_marker(lab, sid)[0]
                    target = [dict(m) for m in expected]
                    if exe == previous:
                        target[0].pop('sourceChapterId', None)
                        for key in initial:
                            target[0].pop(key, None)
                    elif sid == next(iter(rows)):
                        target[0]['needsReview'] = True
                        target[0].update(initial)
                    elif not target[0].get('sourceChapterId'):
                        raise RuntimeError("missing_chapter_link")
                    elif step == 2:
                        target = revision
                    elif any(target[0][key] != value for key, value in initial.items()):
                        raise RuntimeError('unexpected_revision')
                    if actual != target:
                        raise RuntimeError("reopen_source_drift")
                    detail = api(lab, "sessions/detail?id=" + sid)
                    if len(detail["turns"]) != 25 or len(detail["chapters"]) != 1:
                        raise RuntimeError("reopen_history_drift")
                    if exe == current and sid != next(iter(rows)) and target[0]['sourceChapterId'] != detail['chapters'][0]['id']:
                        raise RuntimeError("wrong_chapter_link")
                if exe == current:
                    attempts = api(lab, 'usage?sessionId=' + sid)['attempts']
                    if len(attempts) != 1 or attempts[0]['purpose'] != 'rollup' or attempts[0]['status'] != 'success':
                        raise RuntimeError('rollup_usage_drift')
                    if step == 0:
                        baseline = attempts
                        api(lab, 'memories', dict(sessionId=sid, id=target[0]['id'], action='replace', revision=0,
                                                  content='PT_CHANGED', reason='PT_EVIDENCE'))
                        revision = memories_by_marker(lab, sid)[0]
                        if (revision[0]['revision'] != 1 or revision[0]['content'] != 'PT_CHANGED'
                                or revision[0]['history'][0]['content'] != target[0]['content']):
                            raise RuntimeError('bad_revision')
                    elif attempts != baseline:
                        raise RuntimeError('usage_drift')
        db = sqlite3.connect((root / "data" / "pi-tavern.db").as_uri() + "?mode=ro", uri=True)
        try:
            if (db.execute("PRAGMA integrity_check").fetchall() != [("ok",)]
                    or db.execute("PRAGMA foreign_key_check").fetchone()):
                raise RuntimeError("invalid_fixture_db")
        finally:
            db.close()


@contextmanager
def resolve_binary(binary):
    if binary:
        yield str(Path(binary).resolve(strict=True))
        return
    with tempfile.TemporaryDirectory(prefix="ptmem-build-") as temp:
        exe = Path(temp) / "pi-tavern.exe"
        subprocess.run([
            "go", "build", "-o", str(exe), "./cmd/pi-tavern",
        ], env=dict(os.environ, CGO_ENABLED="0"), cwd=ROOT, check=True)
        yield str(exe)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="isolated pi-tavern exe; builds temp exe when omitted")
    parser.add_argument("--runtime", default="", help="bundled Pi runtime dir; enables real pi_rpc run")
    parser.add_argument("--previous-binary", help="trusted old exe for synthetic old/new/new/old DB check")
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
    try:
        with resolve_binary(args.binary) as binary:
            if args.previous_binary:
                verify_reopen(args.previous_binary, binary)
            for mode in modes:
                try:
                    paths.append(run_mode(binary, runtime, mode))
                except Exception as exc:
                    paths.append({"mode": mode, "ok": False, "red": ["runtime_error"], "error": type(exc).__name__})
    except Exception as exc:
        print(json.dumps({"ok": False, "error": type(exc).__name__}, separators=(",", ":")))
        return 2

    ok = bool(paths) and all(p.get("ok") for p in paths) and len(paths) == len(modes)
    print(json.dumps({"ok": ok, "paths": paths, "reopen": True if args.previous_binary else None}, ensure_ascii=False, separators=(",", ":")))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
