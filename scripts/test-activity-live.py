#!/usr/bin/env python3
"""Loopback live regression for GET /api/usage activity timelines.

Runs an isolated scripts/ptdev Lab against a synthetic loopback upstream for
both direct and bundled Pi RPC modes, then verifies that the read-only activity
projection matches the SQLite activity ledger without leaking raw tool data or
turning refreshes into upstream requests. Only synthetic data is used.
"""
import argparse
import http.server
import importlib.util
import json
from pathlib import Path
import time
import sqlite3
import sys
import tempfile
import threading
import urllib.error
import urllib.request

HERE = Path(__file__).resolve().parent
ROOT_MARKER = "PTACTREPLY"
SECRET_TOOL = "PRIVATE_SECRET_TOOL"
SECRET_ARG = "PRIVATEARGSSECRET"


def load_helpers():
    spec = importlib.util.spec_from_file_location("pt_activity_context_budget", HERE / "test-context-budget.py")
    mod = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = mod
    spec.loader.exec_module(mod)
    return mod.mh, mod


MH, TCB = load_helpers()
HOST = MH.HOST
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))


class ActivityCapture(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), ActivityHandler)
        self.lock = threading.Lock()
        self.expected = ""
        self.waiting = threading.Event()
        self.release = threading.Event()
        self.requests = 0
        self.seen_markers = []

    def endpoint(self):
        return f"http://{HOST}:{self.server_port}"

    def reset_count(self):
        with self.lock:
            self.requests = 0

    def count(self):
        with self.lock:
            return self.requests


class ActivityHandler(http.server.BaseHTTPRequestHandler):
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

    def reply_sse_content(self, content):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        chunk = {"choices": [{"index": 0, "delta": {"content": content}}]}
        self.wfile.write(("data: " + json.dumps(chunk, ensure_ascii=False) + "\n\n").encode("utf-8"))
        done = {"choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 12, "completion_tokens": 6}}
        self.wfile.write(("data: " + json.dumps(done) + "\n\n").encode("utf-8"))
        self.wfile.write(b"data: [DONE]\n\n")

    def reply_sse_tool(self, call_id, name, arguments):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        call = {"index": 0, "id": call_id, "type": "function",
                "function": {"name": name, "arguments": arguments}}
        for delta, reason in [({"role": "assistant", "tool_calls": [call]}, None), ({}, "tool_calls")]:
            packet = {"choices": [{"index": 0, "delta": delta, "finish_reason": reason}]}
            self.wfile.write(("data: " + json.dumps(packet, ensure_ascii=False) + "\n\n").encode("utf-8"))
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
        has_tool_result = any(m["role"] == "tool" for m in messages)
        with self.server.lock:
            self.server.requests += 1
            marker = self.server.expected
            if marker and marker in combined:
                self.server.seen_markers.append(marker)
            else:
                return self.reply_json(400, {"error":{"message":"missing synthetic marker"}})
        combined = marker
        if "PTACTCANCEL" in combined:
            if not has_tool_result:
                return self.reply_sse_tool("call_act_cancel_secret", "update_vars",
                                           json.dumps({"patch": {"PTACT_STAGED": "PRIVATEVARSECRET"}}))
            self.server.waiting.set()
            self.server.release.wait(30)
            return
        failure_turn = "PTACTFAIL" in combined
        if failure_turn and has_tool_result:
            return self.reply_json(400, {"error": {"message": "synthetic activity tool continuation failure",
                                                   "type": "invalid_request_error"}})
        if "PTACTCHANGE" in combined:
            if has_tool_result:
                return self.reply_sse_content("PTACTCHANGE")
            return self.reply_sse_tool("call_change", "update_vars", json.dumps({"patch": {"hp": 82}}))
        if "PTACTOK" in combined:
            if has_tool_result:
                return self.reply_sse_content(ROOT_MARKER + " PTACTOK")
            return self.reply_sse_tool("call_act_ok_secret", "card_lore", json.dumps({"query": "PTACTOK"}))
        if "PTACTOTHER" in combined:
            if has_tool_result:
                return self.reply_sse_content(ROOT_MARKER + " PTACTOTHER")
            return self.reply_sse_tool("call_act_other_secret", SECRET_TOOL, json.dumps({"arg": SECRET_ARG}))
        if failure_turn:
            if has_tool_result:
                return self.reply_json(400, {"error": {"message": "synthetic activity tool continuation failure"}})
            return self.reply_sse_tool("call_act_fail_secret", "update_vars",
                                       json.dumps({"patch": {"PTACT_STAGED": "PRIVATEVARSECRET"}}))
        if "PTACTISOLATE" in combined:
            return self.reply_sse_content(ROOT_MARKER + " PTACTISOLATE")
        if "PTACTTMP" in combined:
            return self.reply_sse_content(ROOT_MARKER + " PTACTTMP")
        return self.reply_sse_content(ROOT_MARKER + " PTACTNORMAL")


def get_usage(lab, sid):
    req = urllib.request.Request(lab.origin + "/api/usage?sessionId=" + sid, method="GET")
    try:
        with OPENER.open(req, timeout=60) as res:
            status, raw = res.status, res.read()
    except urllib.error.HTTPError as exc:
        status, raw = exc.code, exc.read()
    try:
        parsed = json.loads(raw.decode("utf-8"))
    except Exception:
        parsed = None
    return status, parsed, raw.decode("utf-8", "replace")


def chat(lab, server, sid, marker):
    server.expected = marker
    return TCB.post_stream(lab, {"sessionId": sid, "content": marker + " 请继续推进合成剧情。"})


def turn_count(lab, sid):
    return len(MH.api(lab, "sessions/detail?id=" + sid).get("turns", []))


def count_marker_turns(lab, sid, marker):
    turns = MH.api(lab, "sessions/detail?id=" + sid).get("turns", [])
    return sum(1 for t in turns if marker in str(t.get("content") or ""))


KINDS = {"card_lore", "recall_history", "memory_store", "update_vars", "other"}
PERMS = {"read", "write"}
STATUSES = {"running", "returned", "failed", "cancelled", "denied"}
STORIES = {"staging", "committed", "rejected", "revoked"}
SENSITIVE = [SECRET_TOOL, SECRET_ARG, "PRIVATEVARSECRET", "call_act_ok_secret",
             "call_act_other_secret", "call_act_fail_secret", "call_act_cancel_secret", "未知工具"]


def run_shape_ok(run):
    if not isinstance(run, dict):
        return False
    if not isinstance(run.get("runId"), str) or not run["runId"]:
        return False
    if run.get("story") not in STORIES or not isinstance(run.get("truncated"), bool):
        return False
    if not isinstance(run.get("turnId"), int) or not isinstance(run.get("candidateId"), str):
        return False
    started, ended = run.get("startedAt"), run.get("endedAt")
    if not isinstance(started, int) or started <= 0 or not isinstance(ended, int) or ended < 0:
        return False
    if ended and ended < started:
        return False
    tools = run.get("tools")
    if not isinstance(tools, list) or len(tools) > 100 or not all(tool_shape_ok(t) for t in tools):
        return False
    return not (run.get("truncated") is True and len(tools) != 100)


def tool_shape_ok(tool):
    if not isinstance(tool, dict):
        return False
    if not isinstance(tool.get("seq"), int) or tool["seq"] <= 0:
        return False
    if tool.get("kind") not in KINDS or tool.get("permission") not in PERMS or tool.get("status") not in STATUSES:
        return False
    started, ended = tool.get("startedAt"), tool.get("endedAt")
    if not isinstance(started, int) or started <= 0 or not isinstance(ended, int) or ended < 0:
        return False
    if tool.get("status") == "running":
        return ended == 0
    return ended >= started


def ledger_check(lab, sid, runs):
    db_path = lab.tmp / "data" / "pi-tavern.db"
    db = sqlite3.connect(db_path.as_uri() + "?mode=ro", uri=True)
    try:
        rows = db.execute("SELECT * FROM activity WHERE session_id=?", (sid,)).fetchall()
        blob = json.dumps(rows, ensure_ascii=False)
        leaked = [s for s in SENSITIVE if s in blob]
        stage_count = sum(1 for row in rows if "story.stage" in row)
        tool_starts = sum(1 for row in rows if "execute.start" in row or "execute.deny" in row)
        api_tools = sum(len(r.get("tools", [])) for r in runs)
        return {
            "noRawSensitive": not leaked,
            "runCountMatch": len(runs) == min(stage_count, 100),
            "toolStartsCover": tool_starts >= api_tools,
        }
    finally:
        db.close()


def run_mode(binary, runtime, mode):
    checks = []
    facts = {"mode": mode}

    def check(name, ok):
        checks.append({"name": name, "ok": bool(ok)})

    server = ActivityCapture()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with tempfile.TemporaryDirectory(prefix="ptactivity-") as tmp:
            root = Path(tmp)
            with MH.open_fixture_db(binary, root, runtime) as lab:
                saved = MH.configure(lab, mode, server.endpoint())
                if mode == "pi_rpc":
                    pi = saved.get("pi") or {}
                    check("runtime_bundled_pi_rpc", saved.get("effectiveRuntimeMode") == "pi_rpc"
                          and pi.get("source") == "bundled" and pi.get("available") is True)
                else:
                    check("runtime_direct", saved.get("effectiveRuntimeMode") == "direct")
                card_id = MH.make_card(lab)
                sid_a = MH.create_session(lab, card_id, "活动账本主局", 1)

                res_ok = chat(lab, server, sid_a, "PTACTOK")
                check("ok_turn_done", res_ok.get("terminal") == "done" and res_ok.get("has_done_event") and not res_ok.get("has_error"))
                check("ok_upstream_seen", "PTACTOK" in server.seen_markers)
                st1, p1, raw1 = get_usage(lab, sid_a)
                acts1 = p1.get("activity") if isinstance(p1, dict) else None
                check("usage_has_attempts_and_activity", st1 == 200 and isinstance(p1.get("attempts"), list) and isinstance(acts1, list))
                check("ok_activity_one_run", isinstance(acts1, list) and len(acts1) == 1 and all(run_shape_ok(r) for r in acts1))
                run_ok = acts1[0] if isinstance(acts1, list) and len(acts1) == 1 else {}
                tools_ok = run_ok.get("tools") or []
                check("ok_story_committed", run_ok.get("story") == "committed" and run_ok.get("turnId", 0) > 0
                      and isinstance(run_ok.get("candidateId"), str) and run_ok.get("candidateId") != ""
                      and run_ok.get("endedAt", 0) >= run_ok.get("startedAt", 1))
                check("ok_local_tool_returned", len(tools_ok) == 1 and tools_ok[0].get("kind") == "card_lore"
                      and tools_ok[0].get("permission") == "read" and tools_ok[0].get("status") == "returned")

                # Unknown names never project as a known local tool.
                res_other = chat(lab, server, sid_a, "PTACTOTHER")
                check("other_request_reached", "PTACTOTHER" in server.seen_markers and res_other.get("terminal") in ("error", "done"))
                st2, p2, raw2 = get_usage(lab, sid_a)
                acts2 = p2.get("activity") or []
                check("other_two_runs_newest_first", len(acts2) == 2 and acts2[0].get("runId") != run_ok.get("runId")
                      and all(run_shape_ok(r) for r in acts2))
                other_tools = acts2[0].get("tools") if acts2 else []
                check("unknown_never_authorized", other_tools == [])
                check("other_terminal_matches_story", (acts2[0]["story"] == "committed") == res_other.get("has_done_event"))
                check("other_no_raw_secret_in_api", not any(s in raw2 for s in SENSITIVE))

                # Tool continuation failure: run must not commit and no final reply is persisted.
                replies_before = count_marker_turns(lab, sid_a, ROOT_MARKER)
                res_fail = chat(lab, server, sid_a, "PTACTFAIL")
                check("fail_turn_not_done", res_fail.get("terminal") != "done" and not res_fail.get("has_done_event"))
                check("fail_reply_not_committed", count_marker_turns(lab, sid_a, ROOT_MARKER) == replies_before)
                st3, p3, raw3 = get_usage(lab, sid_a)
                acts3 = p3.get("activity") or []
                run_fail = acts3[0] if acts3 else {}
                fail_tools = run_fail.get("tools") or []
                check("fail_activity_three_runs", len(acts3) == 3 and all(run_shape_ok(r) for r in acts3))
                check("fail_story_uncommitted", run_fail.get("story") in ("revoked", "rejected")
                      and run_fail.get("story") != "committed" and run_fail.get("turnId") == 0
                      and run_fail.get("candidateId") == "" and run_fail.get("endedAt", 0) >= run_fail.get("startedAt", 1))
                check("fail_tool_settled", len(fail_tools) == 1 and fail_tools[0].get("kind") == "update_vars"
                      and fail_tools[0].get("status") in ("returned", "failed", "cancelled"))
                check("fail_no_raw_secret_in_api", not any(s in raw3 for s in SENSITIVE))
                check("ok_usage_linked_once", len(p1["attempts"]) == 2 and {r["runId"] for r in p1["attempts"]} == {run_ok["runId"]}
                      and {r["attempt"] for r in p1["attempts"]} == {1,2})
                check("failed_vars_rolled_back", "PRIVATEVARSECRET" not in json.dumps(MH.api(lab, "sessions/detail?id=" + sid_a)))
                # Abort the real response stream while the continuation is blocked upstream.
                sid_c = MH.create_session(lab, card_id, "活动账本取消局", 1)
                server.expected = "PTACTCANCEL"
                req = urllib.request.Request(lab.origin + "/api/chat/stream",
                    data=json.dumps({"sessionId": sid_c, "content": "PTACTCANCEL"}).encode(),
                    headers={"Content-Type": "application/json"})
                with OPENER.open(req, timeout=60) as stream:
                    check("cancel_after_tool", server.waiting.wait(20))
                deadline = time.monotonic() + 10
                while True:
                    _, pc, rawc = get_usage(lab, sid_c)
                    crun = (pc["activity"] or [{}])[0]
                    if (crun.get("story") == "revoked" and not any(a["status"] == "pending" for a in pc["attempts"])) or time.monotonic() > deadline:
                        break
                    time.sleep(.05)
                server.release.set()
                check("cancel_not_committed", crun.get("story") == "revoked" and not crun.get("turnId") and not crun.get("candidateId"))
                check("cancel_usage", len(pc["attempts"]) == 2 and pc["attempts"][0]["status"] == "cancelled")
                check("cancel_tool_returned", len(crun.get("tools", [])) == 1 and crun["tools"][0]["status"] == "returned" and crun["tools"][0]["kind"] == "update_vars")
                check("cancel_rollback", turn_count(lab,sid_c) == 2 and "PRIVATEVARSECRET" not in json.dumps(MH.api(lab, "sessions/detail?id=" + sid_c)) and not any(s in rawc for s in SENSITIVE))
                facts["runs"] = len(acts3)

                # Refresh is read-only and must not emit any upstream request.
                server.reset_count()
                ra1, pa1, rraw1 = get_usage(lab, sid_a)
                ra2, pa2, rraw2 = get_usage(lab, sid_a)
                check("refresh_no_upstream_request", server.count() == 0)
                check("refresh_same_readonly_projection", ra1 == 200 and ra2 == 200
                      and pa1.get("activity") == pa2.get("activity")
                      and pa1.get("attempts") == pa2.get("attempts"))

                # Scope assertions to diagnostics, not player-owned story/state.
                traces = [e for res in (res_ok, res_other, res_fail) for e in res['events']
                          if e['type'] == 'tool_trace']
                def clean(value):
                    text = json.dumps(value, ensure_ascii=False)
                    return not any(secret in text for secret in SENSITIVE)
                check('sse_projected', clean(traces) and {'card_lore','update_vars'}.issubset(
                    {e.get('toolName') for e in traces}))
                check('story_preserved', any(ROOT_MARKER in e.get('delta','') for e in res_ok['events']))
                audit = MH.api(lab, 'turn/audit?sessionId=' + sid_a)['audit']
                txs = MH.api(lab, 'turn/transactions?sessionId=' + sid_a)['transactions']
                check('audit_projected', clean(audit) and any(a.get('callId','').startswith('call:') for a in audit))
                check('tx_projected', clean(txs) and len(txs)==3 and all(
                    not {'baseVarsJson','baseWiStateJson','allowedTools','reason'}.intersection(t) for t in txs))
                for path in ('audit','transactions'):
                    try:
                        with OPENER.open(lab.origin + '/api/turn/' + path, timeout=10) as reply:
                            code = reply.status
                    except urllib.error.HTTPError as exc:
                        code = exc.code
                    check(path + '_requires_scope', code == 400)
                db = sqlite3.connect((lab.tmp / 'data' / 'pi-tavern.db').as_uri() + '?mode=ro', uri=True)
                try:
                    db_audit = db.execute('SELECT * FROM turn_audit WHERE session_id IN (?,?)', (sid_a,sid_c)).fetchall()
                    check('audit_storage_clean', bool(db_audit) and clean(db_audit))
                    states = [json.loads(r[0] or '{}') for r in db.execute(
                        "SELECT state_json FROM turns WHERE session_id=? AND role='assistant'", (sid_a,))]
                    saved = [v['traces'] for st in states for v in [st, *st.get('swipes', [])] if v.get('traces')]
                    check('saved_traces_clean', bool(saved) and clean(saved))
                finally:
                    db.close()
                check('diagnostics_no_extra_requests', server.count()==0)

                # Another formal session only sees its own runs.
                sid_b = MH.create_session(lab, card_id, "活动账本隔离局", 1)
                res_b = chat(lab, server, sid_b, "PTACTISOLATE")
                check("isolate_turn_done", res_b.get("terminal") == "done" and res_b.get("has_done_event") and not res_b.get("has_error"))
                stb, pb, rawb = get_usage(lab, sid_b)
                acts_b = pb.get("activity") if isinstance(pb, dict) else None
                check("isolate_own_committed_run", stb == 200 and isinstance(acts_b, list) and len(acts_b) == 1
                      and all(run_shape_ok(r) for r in acts_b) and acts_b[0].get("story") == "committed"
                      and acts_b[0].get("tools") == [])
                ids_a = {r.get("runId") for r in acts3}
                ids_b = {r.get("runId") for r in (acts_b or [])}
                check("isolate_cross_session_absent", bool(ids_a) and bool(ids_b) and ids_a.isdisjoint(ids_b))
                sta_after, pa_after, _ = get_usage(lab, sid_a)
                check("isolate_session_a_unchanged", sta_after == 200 and pa_after.get("activity") == acts3)

                # Ephemeral and scratch scopes always return empty activity arrays.
                sid_tmp = MH.create_session(lab, card_id, "活动账本无痕局", 1, temporary=True)
                res_tmp = chat(lab, server, sid_tmp, "PTACTTMP")
                check("ephemeral_turn_done", res_tmp.get("terminal") == "done" and res_tmp.get("has_done_event") and not res_tmp.get("has_error"))
                stt, pt, rawt = get_usage(lab, sid_tmp)
                acts_t = pt.get("activity") if isinstance(pt, dict) else None
                check("ephemeral_empty_activity", stt == 200 and acts_t == [] and pt.get("attempts") == [])
                scratch = MH.api(lab, "sessions", {"cardId": "__scratch__", "title": "活动账本草稿局", "ephemeral": False})["session"]["id"]
                sts, ps, raws = get_usage(lab, scratch)
                check("scratch_empty_activity", sts == 200 and ps.get("activity") == [] and ps.get("attempts") == [])
                sta_after2, pa_after2, _ = get_usage(lab, sid_a)
                stb_after2, pb_after2, _ = get_usage(lab, sid_b)
                check("ephemeral_scratch_no_formal_leak", sta_after2 == 200 and pa_after2.get("activity") == acts3
                      and stb_after2 == 200 and pb_after2.get("activity") == acts_b)
                check("ephemeral_scratch_no_raw_secret", not any(s in rawt or s in raws for s in SENSITIVE))

                # SQLite activity rows must agree with the API projection and carry no raw data.
                ledger_a = ledger_check(lab, sid_a, acts3)
                ledger_b = ledger_check(lab, sid_b, acts_b or [])
                check("sqlite_ledger_matches_api", all(ledger_a.values()) and all(ledger_b.values()))
                facts["ledger"] = ledger_a
    except Exception as exc:
        return {"mode": mode, "ok": False, "red": ["runtime_error"], "error": type(exc).__name__,
                "checks": checks, "facts": facts}
    finally:
        server.release.set()
        server.shutdown()
        server.server_close()
    red = [c["name"] for c in checks if not c["ok"]]
    return {"mode": mode, "ok": not red, "red": red, "checks": checks, "facts": facts}


def build_parser():
    parser = argparse.ArgumentParser(description="Isolated live activity ledger regression")
    parser.add_argument("--binary")
    parser.add_argument("--runtime", default="", help="bundled Pi runtime dir; enables real pi_rpc run")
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
        return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit(130)
