#!/usr/bin/env python3
"""Black-box regression for the live usage ledger (GET /api/usage?sessionId=...).

Reuses the isolated synthetic Lab and loopback upstream from the memory/budget
regressions. No personal Pi config, real cards, chats, credentials or external
endpoints are touched; Pi-provided estimates are never asserted as exact token
counts and unknown cost always stays null.
"""
import argparse
import http.server
import importlib.util
import json
import sys
import tempfile
import threading
import urllib.parse
import urllib.request
from pathlib import Path
from urllib.error import HTTPError

HERE = Path(__file__).resolve().parent


def load_fixture(name, filename):
    spec = importlib.util.spec_from_file_location(name, HERE / filename)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


MH = load_fixture("pt_usage_history_fixture", "test-memory-history.py")
TCB = load_fixture("pt_usage_budget_fixture", "test-context-budget.py")
HOST, OPENER = MH.HOST, MH.OPENER
CHAT_REPLY = "PTUSAGECHATREPLY"
OK_USAGE = {"prompt_tokens": 120, "completion_tokens": 30, "prompt_cache_hit_tokens": 40}
PURPOSES = {"main", "tool", "retry", "rollup", "raw"}
PROTOCOLS = {"chat", "responses", "gemini", "pi"}
STATUSES = {"pending", "success", "error", "cancelled"}
REQUIRED = (
    "runId", "attempt", "purpose", "protocol", "status",
    "input", "read", "write", "output", "costUsd", "priceVersion",
    "createdAt", "window", "estimate", "reserve", "recalls",
)


class UsageHandler(http.server.BaseHTTPRequestHandler):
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
            return self.send_error(404)
        self._json(200, {"data": [{"id": "ptdev"}]})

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
        with self.server.lock:
            mode = self.server.mode
            self.server.records.append({"mode": mode, "text": combined})
        if mode == "error400":
            return self._json(400, {"error": {
                "message": "invalid_request_error: synthetic bad request",
                "type": "invalid_request_error",
                "code": "invalid_request_error",
            }})
        self._sse(mode)

    def _sse(self, mode):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()

        def send(packet):
            self.wfile.write(("data: " + json.dumps(packet, ensure_ascii=False) + "\n\n").encode("utf-8"))

        def chunk(delta, reason=None, usage=None):
            packet = {"choices": [{"index": 0, "delta": delta, "finish_reason": reason}]}
            if usage is not None:
                packet["usage"] = usage
            send(packet)

        chunk({"role": "assistant", "content": CHAT_REPLY})
        if mode == "ok":
            chunk({}, "stop", OK_USAGE)
        elif mode == "zero":
            chunk({}, "stop", {"prompt_tokens": 0, "completion_tokens": 0})
        elif mode == "nousage":
            chunk({}, "stop")
        elif mode == "dup":
            for index in range(4):
                chunk({}, "stop" if index == 3 else None, OK_USAGE)
        else:
            chunk({}, "stop")
        self.wfile.write(b"data: [DONE]\n\n")


class UsageCapture(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), UsageHandler)
        self.mode = "ok"
        self.records = []
        self.lock = threading.Lock()

    def endpoint(self):
        return f"http://{HOST}:{self.server_port}"

    def set_mode(self, mode):
        with self.lock:
            self.mode = mode

    def marker_hits(self, marker):
        with self.lock:
            return sum(1 for record in self.records if marker in record["text"])


def get_usage(lab, sid):
    url = lab.origin + "/api/usage?sessionId=" + urllib.parse.quote(sid)
    try:
        with OPENER.open(urllib.request.Request(url), timeout=30) as response:
            raw = response.read().decode("utf-8", "replace")
            status = response.status
    except HTTPError as exc:
        raw = exc.read().decode("utf-8", "replace")
        status = exc.code
    except Exception:
        return 0, None, ""
    try:
        payload = json.loads(raw)
    except Exception:
        payload = None
    return status, payload, raw


def attempts_of(status, payload):
    if status != 200 or not isinstance(payload, dict):
        return None
    attempts = payload.get("attempts")
    return attempts if isinstance(attempts, list) else None


def opt_int(value):
    return value is None or (isinstance(value, int) and not isinstance(value, bool) and value >= 0)


def shape_ok(attempt):
    if not isinstance(attempt, dict) or any(key not in attempt for key in REQUIRED):
        return False
    if not isinstance(attempt.get("runId"), str) or not attempt["runId"]:
        return False
    if not isinstance(attempt.get("attempt"), int) or isinstance(attempt.get("attempt"), bool) or attempt["attempt"] < 1:
        return False
    if attempt.get("purpose") not in PURPOSES or attempt.get("protocol") not in PROTOCOLS:
        return False
    if attempt.get("status") not in STATUSES:
        return False
    if not all(opt_int(attempt.get(key)) for key in ("input", "read", "write", "output")):
        return False
    if not (attempt.get("costUsd") is None or isinstance(attempt.get("costUsd"), (int, float))):
        return False
    if not isinstance(attempt.get("priceVersion"), str):
        return False
    if not isinstance(attempt.get("createdAt"), int) or isinstance(attempt.get("createdAt"), bool) or attempt["createdAt"] < 1_000_000_000_000:
        return False
    if not opt_int(attempt.get("window")) or not opt_int(attempt.get("reserve")):
        return False
    estimate = attempt.get("estimate")
    if not (estimate is None or isinstance(estimate, bool) or opt_int(estimate)):
        return False
    recalls = attempt.get("recalls")
    if not isinstance(recalls, list):
        return False
    for recall in recalls:
        if not isinstance(recall, dict) or "id" not in recall or "reason" not in recall:
            return False
        if recall["id"] is None or not isinstance(recall["reason"], str):
            return False
    return True


def counters(attempt):
    return tuple(attempt.get(key) for key in ("input", "read", "write", "output"))


def chat_turn(lab, sid, marker):
    res = TCB.post_stream(lab, {"sessionId": sid, "content": marker + " 合成用量回归。"})
    return res


def newest_attempt(status, payload):
    attempts = attempts_of(status, payload)
    return attempts[0] if attempts else None


def run_mode(binary, runtime, mode):
    checks, facts = [], {"mode": mode}

    def check(name, ok):
        checks.append({"name": name, "ok": bool(ok)})

    expected_protocol = "pi" if mode == "pi_rpc" else "chat"
    server = UsageCapture()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    raw_responses = []
    try:
        with tempfile.TemporaryDirectory(prefix="ptusage-") as tmp:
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
                sid_a = MH.create_session(lab, card_id, "用量同量回合回归", 1)

                # Turn 1: known upstream usage.
                server.set_mode("ok")
                res1 = chat_turn(lab, sid_a, "PTUSAGE1")
                st1, p1, raw1 = get_usage(lab, sid_a)
                raw_responses.append(raw1)
                a1 = attempts_of(st1, p1)
                check("usage_endpoint_ok", st1 == 200 and a1 is not None)
                check("turn1_chat_ok", res1.get("terminal") == "done" and res1.get("has_done_event") and not res1.get("has_error"))
                check("turn1_one_request", server.marker_hits("PTUSAGE1") == 1)
                turn1 = newest_attempt(st1, p1)
                check("turn1_attempt_shape", bool(a1) and len(a1) == 1 and all(shape_ok(x) for x in a1))
                check("turn1_attempt_fields", bool(turn1) and turn1.get("attempt") == 1
                      and turn1.get("purpose") == "main" and turn1.get("protocol") == expected_protocol
                      and turn1.get("status") == "success")
                check("turn1_unknown_cost", bool(turn1) and turn1.get("costUsd") is None and turn1.get("priceVersion") == "")
                if mode == "direct":
                    check("turn1_counters_match_upstream", bool(turn1) and counters(turn1) == (120, 40, None, 30))
                run1 = turn1.get("runId") if turn1 else None
                facts["turn1"] = dict(turn1) if turn1 else None

                # Turn 2: identical upstream usage must stay a separate attempt.
                res2 = chat_turn(lab, sid_a, "PTUSAGE2")
                st2, p2, raw2 = get_usage(lab, sid_a)
                raw_responses.append(raw2)
                a2 = attempts_of(st2, p2)
                turn2 = newest_attempt(st2, p2)
                run2 = turn2.get("runId") if turn2 else None
                check("turn2_chat_ok", res2.get("terminal") == "done" and res2.get("has_done_event") and not res2.get("has_error"))
                check("turn2_separate_attempt", bool(a2) and len(a2) == 2
                      and bool(run1) and bool(run2) and run1 != run2
                      and a2[0].get("runId") == run2 and a2[1].get("runId") == run1)
                check("turn2_newest_first", bool(a2) and len(a2) == 2
                      and a2[0].get("createdAt", 0) >= a2[1].get("createdAt", 0))
                check("turn2_distinct_attempt_numbers", bool(a2) and len(a2) == 2
                      and all(x.get("attempt") == 1 for x in a2)
                      and all(x.get("purpose") == "main" and x.get("status") == "success" for x in a2))
                if mode == "direct":
                    check("turn2_same_usage_not_merged", bool(a2) and len(a2) == 2
                          and counters(a2[0]) == (120, 40, None, 30)
                          and counters(a2[1]) == (120, 40, None, 30))
                facts["turn2"] = [dict(x) for x in (a2 or [])]

                # Turn 3: four repeated usage events in one response must not accumulate.
                server.set_mode("dup")
                res3 = chat_turn(lab, sid_a, "PTUSAGE3")
                st3, p3, raw3 = get_usage(lab, sid_a)
                raw_responses.append(raw3)
                a3 = attempts_of(st3, p3)
                turn3 = newest_attempt(st3, p3)
                run3 = turn3.get("runId") if turn3 else None
                check("dup_chat_ok", res3.get("terminal") == "done" and res3.get("has_done_event") and not res3.get("has_error"))
                check("dup_one_physical_request", server.marker_hits("PTUSAGE3") == 1)
                check("dup_single_attempt", bool(a3) and len(a3) == 3 and bool(run3) and run3 != run2
                      and sum(1 for x in a3 if x.get("runId") == run3) == 1
                      and a3[0].get("status") == "success")
                if mode == "direct":
                    check("dup_usage_not_summed", bool(turn3) and counters(turn3) == (120, 40, None, 30))
                facts["dup"] = dict(turn3) if turn3 else None

                # Turn 4: explicit zero counters must stay zero, not unknown.
                server.set_mode("zero")
                res4 = chat_turn(lab, sid_a, "PTUSAGE4")
                st4, p4, raw4 = get_usage(lab, sid_a)
                raw_responses.append(raw4)
                a4 = attempts_of(st4, p4)
                turn4 = newest_attempt(st4, p4)
                run4 = turn4.get("runId") if turn4 else None
                check("zero_chat_ok", res4.get("terminal") == "done" and res4.get("has_done_event") and not res4.get("has_error"))
                check("zero_single_attempt", bool(a4) and len(a4) == 4 and bool(run4) and run4 != run3
                      and turn4.get("status") == "success")
                if mode == "direct":
                    check("zero_counters_zero_not_null", bool(turn4) and counters(turn4) == (0, None, None, 0))
                    check("zero_read_write_unknown_null", bool(turn4) and turn4.get("read") is None and turn4.get("write") is None)
                facts["zero"] = dict(turn4) if turn4 else None

                # Turn 5: missing usage is unknown (null), never zero.
                server.set_mode("nousage")
                res5 = chat_turn(lab, sid_a, "PTUSAGE5")
                st5, p5, raw5 = get_usage(lab, sid_a)
                raw_responses.append(raw5)
                a5 = attempts_of(st5, p5)
                turn5 = newest_attempt(st5, p5)
                run5 = turn5.get("runId") if turn5 else None
                check("unknown_chat_ok", res5.get("terminal") == "done" and res5.get("has_done_event") and not res5.get("has_error"))
                check("unknown_single_attempt", bool(a5) and len(a5) == 5 and bool(run5) and run5 != run4
                      and turn5.get("status") == "success")
                check("unknown_cost_null", bool(turn5) and turn5.get("costUsd") is None and turn5.get("priceVersion") == "")
                if mode == "direct":
                    check("unknown_counters_null_not_zero", bool(turn5) and counters(turn5) == (None, None, None, None))
                facts["unknown"] = dict(turn5) if turn5 else None

                # Turn 6: failed 400 request is recorded with unknown usage.
                server.set_mode("error400")
                res6 = chat_turn(lab, sid_a, "PTUSAGE400")
                st6, p6, raw6 = get_usage(lab, sid_a)
                raw_responses.append(raw6)
                a6 = attempts_of(st6, p6)
                new6 = a6[:len(a6) - len(a5)] if a6 is not None and a5 is not None and len(a6) >= len(a5) else []
                check("error400_chat_error", res6.get("terminal") == "error" and res6.get("has_error") and not res6.get("has_done_event"))
                check("error400_physical_request", server.marker_hits("PTUSAGE400") >= 1)
                check("error400_attempt_recorded", len(new6) >= 1 and all(x.get("status") == "error" for x in new6)
                      and all(x.get("purpose") == "main" for x in new6)
                      and (mode != "direct" or len(new6) == 1))
                check("error400_cost_unknown", len(new6) >= 1 and all(x.get("costUsd") is None and x.get("priceVersion") == "" for x in new6))
                if mode == "direct":
                    check("error400_unknown_counters_null", len(new6) == 1 and counters(new6[0]) == (None, None, None, None))
                facts["error400"] = [dict(x) for x in new6]

                # Session B isolates its own attempts and run ids.
                sid_b = MH.create_session(lab, card_id, "用量会话隔离回归", 1)
                server.set_mode("ok")
                resb = chat_turn(lab, sid_b, "PTUSAGEB")
                stb, pb, rawb = get_usage(lab, sid_b)
                raw_responses.append(rawb)
                ab = attempts_of(stb, pb)
                check("session_b_chat_ok", resb.get("terminal") == "done" and resb.get("has_done_event") and not resb.get("has_error"))
                check("session_b_only_own_attempt", bool(ab) and len(ab) == 1 and shape_ok(ab[0])
                      and ab[0].get("purpose") == "main" and ab[0].get("status") == "success")
                runb = ab[0].get("runId") if ab else None
                st_a_final, p_a_final, raw_a_final = get_usage(lab, sid_a)
                raw_responses.append(raw_a_final)
                a_final = attempts_of(st_a_final, p_a_final)
                run_ids_a = {x.get("runId") for x in (a_final or []) if isinstance(x, dict)}
                run_ids_b = {x.get("runId") for x in (ab or []) if isinstance(x, dict)}
                check("session_usage_isolated", bool(run_ids_a) and bool(run_ids_b)
                      and runb not in run_ids_a and run_ids_a.isdisjoint(run_ids_b))

                # Ephemeral session must not leak into formal ledgers or survive restart.
                temp_sid = MH.create_session(lab, card_id, "用量无痕回归", 1, temporary=True)
                server.set_mode("ok")
                rest = chat_turn(lab, temp_sid, "PTUSAGETMP")
                stt, pt, rawt = get_usage(lab, temp_sid)
                raw_responses.append(rawt)
                at = attempts_of(stt, pt)
                check("ephemeral_chat_ok", rest.get("terminal") == "done" and rest.get("has_done_event") and not rest.get("has_error"))
                temp_runs = {x.get("runId") for x in (at or []) if isinstance(x, dict)}
                st_a2, p_a2, raw_a2 = get_usage(lab, sid_a)
                raw_responses.append(raw_a2)
                stb2, pb2, rawb2 = get_usage(lab, sid_b)
                raw_responses.append(rawb2)
                a_before = attempts_of(st_a2, p_a2)
                b_before = attempts_of(stb2, pb2)
                before_run_ids = {x.get("runId") for x in (a_before or []) + (b_before or []) if isinstance(x, dict)}
                check("ephemeral_no_formal_change", a_before == a_final and b_before == ab and bool(a_final) and bool(ab))
                check("ephemeral_no_formal_leak", temp_runs.isdisjoint(before_run_ids)
                      and (at is None or all(shape_ok(x) for x in at)))
                facts["ephemeralAttempts"] = len(at) if at is not None else None

            # Restart the same synthetic data directory.
            with MH.open_fixture_db(binary, root, runtime) as lab2:
                st_ar, p_ar, raw_ar = get_usage(lab2, sid_a)
                raw_responses.append(raw_ar)
                st_br, p_br, raw_br = get_usage(lab2, sid_b)
                raw_responses.append(raw_br)
                a_restart = attempts_of(st_ar, p_ar)
                b_restart = attempts_of(st_br, p_br)
                check("restart_usage_a_persisted", st_ar == 200 and a_restart == a_before and bool(a_before))
                check("restart_usage_b_persisted", st_br == 200 and b_restart == b_before and bool(b_before))
                check("restart_all_attempts_shape", bool(a_restart) and all(shape_ok(x) for x in a_restart)
                      and bool(b_restart) and all(shape_ok(x) for x in b_restart))
                st_tr, p_tr, raw_tr = get_usage(lab2, temp_sid)
                raw_responses.append(raw_tr)
                temp_restart = attempts_of(st_tr, p_tr)
                check("restart_ephemeral_not_persisted",
                      st_tr == 404 or (st_tr == 200 and temp_restart == []))
                sid_c = MH.create_session(lab2, card_id, "重启后用量回归", 1)
                server.set_mode("ok")
                resc = chat_turn(lab2, sid_c, "PTUSAGERESTART")
                stc, pc, rawc = get_usage(lab2, sid_c)
                raw_responses.append(rawc)
                ac = attempts_of(stc, pc)
                check("restart_new_chat_ok", resc.get("terminal") == "done" and resc.get("has_done_event") and not resc.get("has_error"))
                new_runs = {x.get("runId") for x in (ac or []) if isinstance(x, dict)}
                old_runs = {x.get("runId") for x in (a_before or []) + (b_before or []) if isinstance(x, dict)} | temp_runs
                check("restart_new_run_isolated", bool(ac) and len(ac) == 1 and shape_ok(ac[0])
                      and bool(new_runs) and new_runs.isdisjoint(old_runs))
                check("usage_no_body_or_secret", all("PTUSAGE" not in raw and "fixture-only" not in raw
                                                     for raw in raw_responses))
                facts["restartCounts"] = {"a": len(a_before or []), "b": len(b_before or []), "c": len(ac or [])}
    except Exception as exc:
        return {"mode": mode, "ok": False, "red": ["runtime_error"], "error": type(exc).__name__, "checks": checks, "facts": facts}
    finally:
        server.shutdown()
        server.server_close()

    red = [item["name"] for item in checks if not item["ok"]]
    return {"mode": mode, "ok": len(red) == 0, "red": red, "checks": checks, "facts": facts}


def build_parser():
    parser = argparse.ArgumentParser(description="Isolated live usage ledger regression")
    parser.add_argument("--binary", default="", help="isolated pi-tavern exe; builds temp exe when omitted")
    parser.add_argument("--runtime", default="", help="bundled Pi runtime dir; enables real pi_rpc run")
    parser.add_argument("--json", action="store_true")
    return parser


def main(argv=None):
    args = build_parser().parse_args(argv)
    runtime = None
    if args.runtime:
        runtime = Path(args.runtime).resolve()
        if not runtime.is_dir():
            print(json.dumps({"ok": False, "error": "runtime_dir_missing"}, separators=(",", ":")))
            return 2
    modes = ["direct"] + (["pi_rpc"] if runtime is not None else [])
    with MH.resolve_binary(args.binary) as binary:
        results = [run_mode(binary, runtime, mode) for mode in modes]
    ok = all(result["ok"] for result in results)
    if args.json:
        print(json.dumps({"ok": ok, "results": results}, ensure_ascii=False))
    else:
        for result in results:
            print(f"mode={result['mode']} ok={result['ok']} checks={len(result.get('checks', []))}")
            if result.get("error"):
                print(f"  runtime_error {result['error']}")
            for name in result["red"]:
                print(f"  red {name}")
            print("  facts " + json.dumps(result.get("facts", {}), ensure_ascii=False))
    return 0 if ok else 1


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        print("ERROR: " + (str(exc) or "cannot run live usage regression"), file=sys.stderr)
        sys.exit(2)
