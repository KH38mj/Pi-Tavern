#!/usr/bin/env python3
"""Black box regression for optional context-budget retry (docs/MEMORY_CONTEXT.md M3).

Uses only the isolated Lab, synthetic card/upstream and real HTTP request capture.
"""
import argparse, http.server, json, re, shutil, sys, tempfile, threading
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROLLUP_TOKENS = ("专业的小说与角色扮演剧情归档编辑", "原始对话片段", "请归档以下第 #")
FLASH_OPEN, FLASH_CLOSE = "<verbatim_memory_flashback>", "</verbatim_memory_flashback>"
MEM_OPEN, MEM_CLOSE = "<long_term_memories>", "</long_term_memories>"


def load_helpers():
    import importlib.util
    spec = importlib.util.spec_from_file_location("pt_context_budget_fixture", HERE / "test-context-budget.py")
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod.mh, mod


MH, TCB = load_helpers()
HOST, API = MH.HOST, MH.OPENER
RECALL_KEY = MH.FLOOR_MARKERS[5]
SUMMARY = TCB.summary_marker(1, 20)


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def handle_one_request(self):
        try:
            super().handle_one_request()
        except ConnectionResetError:
            if getattr(self, "raw_requestline", b""):
                raise

    def log_message(self, *args):
        pass

    def reply_json(self, status, payload):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def reply_sse(self, content):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        self.wfile.write(("data: " + json.dumps({"choices": [{"delta": {"content": content}}]}) + "\n\n").encode("utf-8"))
        self.wfile.write(b'data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":6}}\n\n')
        self.wfile.write(b"data: [DONE]\n\n")

    def do_GET(self):
        if self.path.split("?", 1)[0] != "/v1/models":
            return self.send_error(404)
        self.reply_json(200, {"data": [{"id": "ptdev"}]})

    def do_POST(self):
        if self.path.split("?", 1)[0] != "/v1/chat/completions":
            return self.send_error(404)
        raw = self.rfile.read(int(self.headers.get("Content-Length", "0") or "0"))
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception:
            body = {}
        messages = MH.normalize_messages(body)
        combined = "\n".join(m["content"] for m in messages)
        if any(tok in combined for tok in ROLLUP_TOKENS):
            found = re.search(r"第 #(\d+) ~ #(\d+) 楼", combined)
            start, end = (int(found.group(1)), int(found.group(2))) if found else (0, 0)
            content = (
                f"<chapter_card><title>PTCBRT{start}_{end}</title>"
                f"<summary>{TCB.summary_marker(start, end)}</summary>"
                f"<state>PTCBRS{start}_{end}STATE</state><hooks>PTCBRH{start}_{end}</hooks>"
                f'<memories><item category="fact">{RECALL_KEY}</item></memories></chapter_card>'
            )
            with self.server.lock:
                self.server.records.append({"rollup": True, "status": 200, "kind": "rollup", "messages": messages, "text": combined})
            return self.reply_sse(content)
        with self.server.lock:
            kind = self.server.error_plan.pop(0) if self.server.error_plan else "ok"
            status = 400 if kind in ("overflow", "invalid") else 200
            self.server.records.append({"rollup": False, "status": status, "kind": kind, "messages": messages, "text": combined})
        if kind == "tool":
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            call = {"index": 0, "id": "call_budget", "type": "function",
                    "function": {"name": "card_lore", "arguments": json.dumps({"query": "sample"})}}
            for delta, reason in [({"role": "assistant", "tool_calls": [call]}, None), ({}, "tool_calls")]:
                packet = {"choices": [{"index": 0, "delta": delta, "finish_reason": reason}]}
                self.wfile.write(("data: " + json.dumps(packet) + chr(10)*2).encode())
            self.wfile.write(b"data: [DONE]" + bytes([10, 10]))
            return
        if kind == "overflow":
            msg = f"{TCB.ERROR_CODE}: synthetic context overflow"
            return self.reply_json(400, {"error": {"message": msg, "type": "invalid_request_error", "code": TCB.ERROR_CODE}})
        if kind == "invalid":
            return self.reply_json(400, {"error": {"message": "invalid_request_error: synthetic bad request", "type": "invalid_request_error", "code": "invalid_request_error"}})
        self.reply_sse(self.server.answer)


class Capture(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), Handler)
        self.answer = TCB.CHAT_REPLY
        self.error_plan, self.records, self.lock = [], [], threading.Lock()

    def endpoint(self):
        return f"http://{HOST}:{self.server_port}"

    def set_plan(self, plan):
        with self.lock:
            self.error_plan, self.records = list(plan), []

    def non_rollup(self):
        with self.lock:
            return [r for r in self.records if not r["rollup"]]


def section(text, tag_open, tag_close):
    start = text.find(tag_open)
    if start < 0:
        return ""
    end = text.find(tag_close, start + len(tag_open))
    return text[start:] if end < 0 else text[start:end + len(tag_close)]


def memory_sig(lab, sid):
    rows = MH.api(lab, f"memories?sessionId={sid}&limit=100").get("memories", [])
    return [(m.get("id"), m.get("content"), m.get("sourceChapterId"), m.get("needsReview")) for m in rows]


def chapter_sig(lab, sid):
    rows = MH.api(lab, f"sessions/chapters?id={sid}").get("chapters", [])
    return [(c.get("id"), c.get("startFloor"), c.get("endFloor"), c.get("summary"), c.get("pinned")) for c in rows]


def marker_count(turns, marker):
    return sum(1 for t in turns if marker in str(t.get("content") or ""))


def archive_session(lab, card_id, title):
    sid = MH.create_session(lab, card_id, title, 25)
    chapters = MH.rollup_chapters(lab, sid, 1)
    if [(c.get("startFloor"), c.get("endFloor")) for c in chapters] != [(1, 20)]:
        raise RuntimeError("unexpected_chapter_ranges")
    memories = MH.api(lab, f"memories?sessionId={sid}&limit=100").get("memories", [])
    if not any(m.get("content") == RECALL_KEY for m in memories):
        raise RuntimeError("missing_archived_recall_memory")
    return sid


def chat(lab, server, sid, content, plan, retry):
    _, got = TCB.set_context(lab, TCB.SUFFICIENT_WINDOW, retry)
    cfg = got.get("settings", {})
    if cfg.get("contextRetry") is not retry or cfg.get("contextWindow") != TCB.SUFFICIENT_WINDOW:
        raise RuntimeError("retry_setting_not_applied")
    server.set_plan(plan)
    res = TCB.post_stream(lab, {"sessionId": sid, "content": content})
    return res, server.non_rollup()


def error_text(res):
    return "\n".join(str(ev.get("error", "")) for ev in res["events"] if ev.get("type") == "error")


def optional_tags(text):
    return FLASH_OPEN in text or MEM_OPEN in text


def memory_keyword_present(text):
    mem = section(text, MEM_OPEN, MEM_CLOSE)
    return bool(mem) and RECALL_KEY in mem


def flashback_present(text):
    flash = section(text, FLASH_OPEN, FLASH_CLOSE)
    return bool(flash) and RECALL_KEY in flash


def add_checks(checks, items):
    for name, ok in items:
        checks.append({"name": name, "ok": bool(ok)})


def run_direct_mode(lab, card_id, server, checks, facts):
    # Optional recall baseline: single archive, one successful request with optional content.
    sid = archive_session(lab, card_id, "预算重试可选召回基线")
    before = MH.session_turns(lab, sid)
    recall_content = f"PTCRBASE {RECALL_KEY} 请继续。"
    res, recs = chat(lab, server, sid, recall_content, [], False)
    t0 = recs[0]["text"] if recs else ""
    msgs0 = recs[0]["messages"] if recs else []
    last0 = msgs0[-1]["content"] if msgs0 else ""
    mem0 = section(t0, MEM_OPEN, MEM_CLOSE)
    flash0 = section(t0, FLASH_OPEN, FLASH_CLOSE)
    after = MH.session_turns(lab, sid)
    add_checks(checks, [
        ("recall_baseline_single_success", len(recs) == 1 and res["terminal"] == "done" and res["has_done_event"] and not res["has_error"]),
        ("recall_baseline_last_input_has_memory_keyword", RECALL_KEY in recall_content and RECALL_KEY in last0 and "PTCRBASE" in last0),
        ("recall_baseline_memory_block_has_archive_keyword", memory_keyword_present(t0)),
        ("recall_baseline_turn_persisted_once", len(after) == len(before) + 2 and marker_count(after, "PTCRBASE") == 1),
    ])
    facts["optionalRecall"] = {
        "requests": len(recs), "memoryKeyword": memory_keyword_present(t0), "flashbackKeyword": flashback_present(t0),
        "summaryHits": t0.count(SUMMARY), "hotMarkers": sum(t0.count(MH.FLOOR_MARKERS[n]) for n in range(21, 26)),
    }

    # Authorized overflow: one shrink retry, success on request #2, no duplicate persistence.
    sid = archive_session(lab, card_id, "预算重试授权成功回归")
    before = MH.session_turns(lab, sid)
    before_mem, before_ch = memory_sig(lab, sid), chapter_sig(lab, sid)
    content = f"PTCRSUCCESS {RECALL_KEY} 请继续。"
    res, recs = chat(lab, server, sid, content, ["overflow"], True)
    r0 = recs[0] if len(recs) > 0 else {"status": 0, "kind": "", "text": "", "messages": []}
    r1 = recs[1] if len(recs) > 1 else {"status": 0, "kind": "", "text": "", "messages": []}
    t0, t1 = r0["text"], r1["text"]
    mem0, flash0 = section(t0, MEM_OPEN, MEM_CLOSE), section(t0, FLASH_OPEN, FLASH_CLOSE)
    last1 = r1["messages"][-1]["content"] if r1["messages"] else ""
    after = MH.session_turns(lab, sid)
    history_ok = all(t1.count(MH.FLOOR_MARKERS[n]) == 1 for n in range(21, 26))
    last_is_user = bool(r1["messages"]) and r1["messages"][-1].get("role") == "user"
    billed = MH.api(lab, "usage?sessionId=" + sid)["attempts"]
    add_checks(checks, [
        ("ledger_rollup_failure_retry", [(a['purpose'],a['status']) for a in billed]==[('retry','success'),('main','error'),('rollup','success')]),
        ("ledger_shrink", len(billed)==3 and billed[0]['runId']==billed[1]['runId'] and not billed[0]['recalls'] and bool(billed[1]['recalls'])),
        ("retry_success_two_physical_requests", len(recs) == 2),
        ("retry_success_first_is_overflow_400", r0["status"] == 400 and r0["kind"] == "overflow"),
        ("retry_success_second_ok_200", r1["status"] == 200 and r1["kind"] == "ok"),
        ("retry_success_second_shorter", bool(t0) and bool(t1) and len(t1) < len(t0)),
        ("retry_success_first_had_optional_content", memory_keyword_present(t0) or flashback_present(t0)),
        ("retry_success_second_no_optional_content", not optional_tags(t1) and t1.count(RECALL_KEY) == 1),
        ("retry_success_history_preserved", history_ok and t1.count(SUMMARY) == 1),
        ("retry_success_latest_input_retained_once", last_is_user and "PTCRSUCCESS" in last1 and RECALL_KEY in last1 and t1.count("PTCRSUCCESS") == 1),
        ("retry_success_terminal_done", res["terminal"] == "done" and res["has_done_event"] and not res["has_error"] and res["saw_sentinel"]),
        ("retry_success_persisted_exactly_once",
         len(after) == len(before) + 2 and marker_count(after, "PTCRSUCCESS") == 1
         and len(TCB.assistant_turns(after)) == len(TCB.assistant_turns(before)) + 1
         and bool(after) and after[-1].get("role") == "assistant" and after[-1].get("content") == TCB.CHAT_REPLY),
    ])
    facts["authorizedSuccess"] = {
        "statuses": [r0["status"], r1["status"]], "payloadLengths": [len(t0), len(t1)],
        "optionalFirst": optional_tags(t0), "memoryFirst": memory_keyword_present(t0), "flashbackFirst": flashback_present(t0),
        "optionalSecond": optional_tags(t1), "historyMarkersSecond": sum(t1.count(MH.FLOOR_MARKERS[n]) for n in range(21, 26)),
        "summaryHitsSecond": t1.count(SUMMARY), "latestInputCountSecond": t1.count("PTCRSUCCESS"),
        "turnDelta": len(after) - len(before), "assistantDelta": len(TCB.assistant_turns(after)) - len(TCB.assistant_turns(before)),
    }

    # Same overflow error twice: stop after 2 requests, error terminal, no duplicate assistant.
    sid = archive_session(lab, card_id, "预算重试同错两次停止回归")
    before = MH.session_turns(lab, sid)
    before_mem, before_ch = memory_sig(lab, sid), chapter_sig(lab, sid)
    content = f"PTCRTWICE {RECALL_KEY} 请继续。"
    res, recs = chat(lab, server, sid, content, ["overflow", "overflow"], True)
    t0 = recs[0]["text"] if len(recs) > 0 else ""
    t1 = recs[1]["text"] if len(recs) > 1 else ""
    after = MH.session_turns(lab, sid)
    add_checks(checks, [
        ("retry_twice_stops_at_two_requests", len(recs) == 2),
        ("retry_twice_both_overflow_400", len(recs) == 2 and all(r["status"] == 400 and r["kind"] == "overflow" for r in recs)),
        ("retry_twice_second_shrunk_no_optional", bool(t0) and bool(t1) and len(t1) < len(t0) and optional_tags(t0) and not optional_tags(t1)),
        ("retry_twice_terminal_error_no_done", res["terminal"] == "error" and res["has_error"] and res["error_contains_code"] and not res["has_done_event"]),
        ("retry_twice_no_duplicate_persistence",
         len(TCB.assistant_turns(after)) == len(TCB.assistant_turns(before)) and marker_count(after, "PTCRTWICE") <= 1
         and memory_sig(lab, sid) == before_mem and chapter_sig(lab, sid) == before_ch),
    ])
    facts["sameErrorTwice"] = {"requests": len(recs), "statuses": [r["status"] for r in recs], "payloadLengths": [len(t0), len(t1)], "terminal": res["terminal"]}

    # Unauthorized: even with shrinkable optional content, only one physical request.
    sid = archive_session(lab, card_id, "预算重试未授权仅一次回归")
    before = MH.session_turns(lab, sid)
    before_mem, before_ch = memory_sig(lab, sid), chapter_sig(lab, sid)
    content = f"PTCRUNAUTH {RECALL_KEY} 请继续。"
    res, recs = chat(lab, server, sid, content, ["overflow"], False)
    t0 = recs[0]["text"] if recs else ""
    after = MH.session_turns(lab, sid)
    add_checks(checks, [
        ("retry_unauthorized_single_request", len(recs) == 1),
        ("retry_unauthorized_had_shrinkable_optional", memory_keyword_present(t0) or flashback_present(t0)),
        ("retry_unauthorized_overflow_error_no_done", res["terminal"] == "error" and res["has_error"] and res["error_contains_code"] and not res["has_done_event"]),
        ("retry_unauthorized_no_duplicate_persistence",
         len(TCB.assistant_turns(after)) == len(TCB.assistant_turns(before)) and marker_count(after, "PTCRUNAUTH") <= 1
         and memory_sig(lab, sid) == before_mem and chapter_sig(lab, sid) == before_ch),
    ])
    facts["unauthorized"] = {"requests": len(recs), "hadOptional": optional_tags(t0), "terminal": res["terminal"]}

    # No optional content: nothing to shrink, authorization must not retry.
    sid = MH.create_session(lab, card_id, "预算重试无可缩减仅一次回归", 3)
    before = MH.session_turns(lab, sid)
    content = "PTCRNOSHRINK 请继续。"
    res, recs = chat(lab, server, sid, content, ["overflow"], True)
    t0 = recs[0]["text"] if recs else ""
    after = MH.session_turns(lab, sid)
    add_checks(checks, [
        ("retry_no_shrinkable_single_request", len(recs) == 1),
        ("retry_no_shrinkable_first_has_no_optional", bool(t0) and not optional_tags(t0)),
        ("retry_no_shrinkable_overflow_error_no_done", res["terminal"] == "error" and res["has_error"] and res["error_contains_code"] and not res["has_done_event"]),
        ("retry_no_shrinkable_no_duplicate_persistence",
         len(TCB.assistant_turns(after)) == len(TCB.assistant_turns(before)) and marker_count(after, "PTCRNOSHRINK") <= 1),
    ])
    facts["nothingToShrink"] = {"requests": len(recs), "hadOptional": optional_tags(t0), "terminal": res["terminal"]}

    # A tool result is a hard boundary, not another retry opportunity.
    sid = archive_session(lab, card_id, "工具续轮超窗")
    before = MH.session_turns(lab, sid)
    res, recs = chat(lab, server, sid, f"PTCRTOOL {RECALL_KEY} 请继续。", ["tool", "overflow"], True)
    billed = MH.api(lab, "usage?sessionId=" + sid)["attempts"]
    add_checks(checks, [
        ("ledger_tool_continuation", [(a['purpose'],a['status']) for a in billed] == [('tool','error'),('main','success'),('rollup','success')]),
        ("ledger_tool_attempt_ids", len(billed)==3 and billed[0]['runId']==billed[1]['runId'] and [a['attempt'] for a in billed]==[2,1,1]),
        ("after_tool_no_third_request", len(recs) == 2 and recs[-1]["kind"] == "overflow"),
        ("after_tool_saw_result", len(recs) >= 2 and any(m["role"] == "tool" for m in recs[1]["messages"])),
        ("after_tool_no_commit", res["terminal"] == "error" and not res["has_done_event"]
          and len(TCB.assistant_turns(MH.session_turns(lab, sid))) == len(TCB.assistant_turns(before))),
    ])
    facts["afterTool"] = {"requests": len(recs), "types": res["types"]}

    # Non-overflow error: never retry even with authorization and shrinkable optional content.
    sid = archive_session(lab, card_id, "预算重试非超窗不重试回归")
    before = MH.session_turns(lab, sid)
    before_mem, before_ch = memory_sig(lab, sid), chapter_sig(lab, sid)
    content = f"PTCRINVALID {RECALL_KEY} 请继续。"
    res, recs = chat(lab, server, sid, content, ["invalid"], True)
    t0 = recs[0]["text"] if recs else ""
    err = error_text(res)
    after = MH.session_turns(lab, sid)
    add_checks(checks, [
        ("retry_non_overflow_single_request", len(recs) == 1),
        ("retry_non_overflow_had_shrinkable_optional", memory_keyword_present(t0) or flashback_present(t0)),
        ("retry_non_overflow_error_no_done", res["terminal"] == "error" and res["has_error"] and not res["error_contains_code"] and "invalid_request_error" in err and not res["has_done_event"]),
        ("retry_non_overflow_no_duplicate_persistence",
         len(TCB.assistant_turns(after)) == len(TCB.assistant_turns(before)) and marker_count(after, "PTCRINVALID") <= 1
         and memory_sig(lab, sid) == before_mem and chapter_sig(lab, sid) == before_ch),
    ])
    facts["nonOverflow"] = {"requests": len(recs), "hadOptional": optional_tags(t0), "terminal": res["terminal"]}


def run_mode(binary, runtime, mode):
    server = Capture()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    dist = MH.ROOT / "dist"
    dist.mkdir(parents=True, exist_ok=True)
    root = Path(tempfile.mkdtemp(prefix="ptbudgetretry-", dir=str(dist)))
    checks, facts = [], {"mode": mode}
    try:
        with MH.open_fixture_db(binary, root, runtime) as lab:
            saved = MH.configure(lab, mode, server.endpoint())
            if mode == "pi_rpc":
                pi = saved.get("pi") or {}
                add_checks(checks, [("runtime_bundled_pi_rpc", saved.get("effectiveRuntimeMode") == "pi_rpc" and pi.get("source") == "bundled" and pi.get("available") is True)])
            else:
                add_checks(checks, [("runtime_direct", saved.get("effectiveRuntimeMode") == "direct")])
            _, on_cfg = TCB.set_context(lab, TCB.SUFFICIENT_WINDOW, True)
            _, off_cfg = TCB.set_context(lab, TCB.SUFFICIENT_WINDOW, False)
            add_checks(checks, [("settings_retry_toggle_roundtrip",
                on_cfg.get("settings", {}).get("contextRetry") is True
                and off_cfg.get("settings", {}).get("contextRetry") is False
                and off_cfg.get("settings", {}).get("contextWindow") == TCB.SUFFICIENT_WINDOW)])
            card_id = MH.make_card(lab)
            run_direct_mode(lab, card_id, server, checks, facts)
    except Exception as exc:
        return {"mode": mode, "ok": False, "red": ["runtime_error"], "error": type(exc).__name__, "checks": checks, "facts": facts}
    finally:
        server.shutdown()
        server.server_close()
        shutil.rmtree(root, ignore_errors=True)
    red = [c["name"] for c in checks if not c["ok"]]
    return {"mode": mode, "ok": len(red) == 0, "red": red, "checks": checks, "facts": facts}


def build_parser():
    parser = argparse.ArgumentParser(description="Isolated black-box budget retry regression")
    parser.add_argument("--binary")
    parser.add_argument("--runtime")
    parser.add_argument("--json", action="store_true")
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    runtime = TCB.resolve_runtime(args.runtime) if args.runtime else None
    modes = ["direct"] + (["pi_rpc"] if runtime else [])
    with MH.resolve_binary(args.binary) as binary:
        results = [run_mode(binary, runtime, mode) for mode in modes]
        ok = all(r["ok"] for r in results)
        if args.json:
            print(json.dumps({"ok": ok, "results": results}, ensure_ascii=False))
        else:
            for result in results:
                print(f"mode={result['mode']} ok={result['ok']} checks={len(result.get('checks', []))}")
                if result.get("error"):
                    print(f"  runtime_error {result['error']}")
                for name in result["red"]:
                    print(f"  red {name}")
                if "optionalRecall" in result.get("facts", {}):
                    print("  facts " + json.dumps(result["facts"], ensure_ascii=False))
        return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        print("ERROR: " + (str(exc) or "cannot run budget retry regression"), file=sys.stderr)
        sys.exit(2)
