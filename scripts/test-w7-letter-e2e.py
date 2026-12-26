#!/usr/bin/env python3
"""W7 sealed-letter end-to-end matrix over an isolated desktop ptdev Lab.

Each round uses a fresh --data-dir, imports the synthetic
scripts/fixtures/w7_sealed_letter_card.json card and a loopback synthetic
upstream that records every HTTP request body and total request count. The
matrix covers minute 1440 A/B branching, local settlement with zero model
requests, restarting the same database without duplicate delivery, and strict
view /api/chat/stream capture on direct and optional bundled Pi paths.

World rule actions, the knowledge channel and strict-view chat all require the
desktop operator credential, which only exists inside the WebView2 window, so
each round drives the desktop app and keeps its one-shot preload channel in
window.__w7Channel instead of sending unauthenticated HTTP.
"""
import argparse
from contextlib import contextmanager
import http.server
import json
from pathlib import Path
import re
import sqlite3
import sys
import threading
import traceback
from urllib.parse import urlsplit
import urllib.request

import ptdev.lab as labmod
from ptdev.lab import (
    HOST, Lab, _terminate, discover, free_port, owns_port, wait_for
)

HERE = Path(__file__).resolve().parent
FIXTURE = HERE / "fixtures" / "w7_sealed_letter_card.json"
CARD_NAME = "雾港杂货铺"
DEFAULT_MODEL = "ptdev"
DEFAULT_ROUNDS = 3
LETTER_SUBJECT = "sealed-letter"
SENTINEL = "W7-SEALED-LETTER-INNER-SENTINEL-9c41"
PUBLIC_PAIR = ["player", "clerk"]
PUBLIC_MESSENGER = ["messenger"]
PUBLIC_NONE = []
# The model-facing public projection of a delivered letter: the job settles at
# its due minute and never carries the sealed body.
DELIVERED_JOB_MARKER = '<job id="sealed-letter" status="settled" due_at="2880"/>'
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))
# Keeps the one-shot desktop operator channel reachable for the test. The
# preload runs before page scripts, but the wrap also covers the reverse order.
OPERATOR_CAPTURE = r"""(() => {
  const alias = fn => function () { const channel = fn(); window.__w7Channel = channel; return channel; };
  if (typeof window.__ptClaimCatchup === 'function') {
    Object.defineProperty(window, '__ptClaimCatchup', { configurable: true, value: alias(window.__ptClaimCatchup) });
    return;
  }
  const define = Object.defineProperty;
  Object.defineProperty = function (target, key, desc) {
    if (target === window && key === '__ptClaimCatchup' && desc && typeof desc.value === 'function') {
      desc = Object.assign({}, desc, { value: alias(desc.value) });
    }
    return define.call(Object, target, key, desc);
  };
})()"""
OPERATOR_READY_JS = ("!!window.__w7Channel && document.readyState==='complete' "
                     "&& !!document.querySelector('#appShell')?.dataset.theme")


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


def request_text(body):
    messages = body.get("messages")
    parts = [flatten_text(m.get("content")) for m in messages if isinstance(m, dict)] if isinstance(messages, list) else []
    if isinstance(body.get("prompt"), str):
        parts.append(body["prompt"])
    return "\n".join(parts)


class W7Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"

    def handle_one_request(self):
        try:
            super().handle_one_request()
        except ConnectionResetError:
            if getattr(self, "raw_requestline", b""):
                raise

    def log_message(self, *args):
        pass

    def _record(self, method, raw):
        with self.server.lock:
            self.server.totalRequests += 1
            body = None
            if raw is not None:
                try:
                    body = json.loads(raw.decode("utf-8"))
                except Exception:
                    body = {}
            self.server.records.append({
                "index": len(self.server.records),
                "method": method,
                "path": self.path.split("?", 1)[0],
                "raw": raw.decode("utf-8", "replace") if raw is not None else "",
                "body": body,
                "text": request_text(body) if isinstance(body, dict) else "",
                "stream": bool(isinstance(body, dict) and body.get("stream")),
            })

    def _json(self, status, payload):
        raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        self._record("GET", None)
        if self.path.split("?", 1)[0] != "/v1/models":
            self.send_error(404)
            return
        self._json(200, {"object": "list", "data": [{"id": DEFAULT_MODEL, "object": "model"}]})

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0") or "0")
        raw = self.rfile.read(length)
        self._record("POST", raw)
        if self.path.split("?", 1)[0] != "/v1/chat/completions":
            self.send_error(404)
            return
        content = "W7 合成回环回复：公开状态已记录。"
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.end_headers()
        chunks = [
            {"id": "chatcmpl-ptw7", "object": "chat.completion.chunk", "created": 0, "model": DEFAULT_MODEL,
             "choices": [{"index": 0, "delta": {"role": "assistant", "content": content}, "finish_reason": None}]},
            {"id": "chatcmpl-ptw7", "object": "chat.completion.chunk", "created": 0, "model": DEFAULT_MODEL,
             "choices": [{"index": 0, "delta": {}, "finish_reason": "stop"}],
             "usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}},
        ]
        for chunk in chunks:
            self.wfile.write(f"data: {json.dumps(chunk, ensure_ascii=False)}\n\n".encode("utf-8"))
            self.wfile.flush()
        self.wfile.write(b"data: [DONE]\n\n")
        self.wfile.flush()


class W7Server(http.server.ThreadingHTTPServer):
    def __init__(self):
        super().__init__((HOST, 0), W7Handler)
        self.lock = threading.Lock()
        self.records = []
        self.totalRequests = 0

    def endpoint(self):
        return f"http://{HOST}:{self.server_port}"

    def count(self):
        with self.lock:
            return self.totalRequests

    def snapshot(self):
        with self.lock:
            return list(self.records)


def api(lab, path, data=None, method=None, timeout=120):
    raw = None
    headers = {}
    if data is not None:
        raw = json.dumps(data, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json"
    request = urllib.request.Request(lab.origin + "/api/" + path, data=raw, headers=headers, method=method)
    with OPENER.open(request, timeout=timeout) as response:
        body = response.read()
    return json.loads(body.decode("utf-8")) if body else {}


def channel_result(lab, method, payload):
    """Call one desktop operator channel method; return ok/status/error/value."""
    code = ("(async()=>{try{const value=await window.__w7Channel.%s(%s);"
            "return {ok:true,value:value};}"
            "catch(e){return {ok:false,status:Number(e&&e.status)||0,error:String((e&&e.code)||e)};}})()"
            ) % (method, json.dumps(payload, ensure_ascii=False))
    result = lab.browser.js(code)
    if not isinstance(result, dict):
        raise RuntimeError("channel_%s_bad_result" % method)
    return result


def channel_call(lab, method, payload):
    """Call one desktop operator channel method; surface its error code."""
    result = channel_result(lab, method, payload)
    if not result.get("ok"):
        raise RuntimeError("channel_%s_%s_%s" % (method, result.get("status"),
                                                str(result.get("error"))[:80]))
    return result["value"]


def knowledge_rejection(lab, payload):
    """Call the knowledge channel expecting a rejection; return status and code."""
    result = channel_result(lab, "worldKnowledge", payload)
    if result.get("ok"):
        return {"rejected": False, "status": None, "error": None}
    return {"rejected": True, "status": result.get("status"), "error": result.get("error")}


def claim_operator(lab):
    """Reload the desktop window with a script that keeps the operator channel."""
    lab.browser.call("Page.addScriptToEvaluateOnNewDocument", source=OPERATOR_CAPTURE)
    lab.browser.call("Page.reload", ignoreCache=True)
    lab.browser.until(OPERATOR_READY_JS, "operator channel", 40)


def configure(lab, mode, endpoint):
    payload = {
        "runtimeMode": mode,
        "runtimePolicyVersion": 1,
        "runtimeSource": "bundled" if mode == "pi_rpc" else "auto",
        "providerType": "openai",
        "apiKey": "fixture-only",
        "baseUrl": endpoint + "/v1",
        "defaultModel": DEFAULT_MODEL,
        "models": [DEFAULT_MODEL],
        "userName": "Tester",
        "magicContextEnabled": False,
        "cacheTtlSeconds": 3600,
        "contextWindow": 65536,
        "contextRetry": False,
    }
    return api(lab, "settings", payload)


def import_card(lab):
    raw = FIXTURE.read_text(encoding="utf-8")
    cards_dir = lab.tmp / "data" / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    (cards_dir / "w7_sealed_letter_card.json").write_text(raw, encoding="utf-8")
    api(lab, "cards/scan", {"dir": str(cards_dir)})
    cards = api(lab, "cards").get("cards", [])
    found = next((card for card in cards if card.get("name") == CARD_NAME), None)
    if not found:
        raise RuntimeError("fixture_card_missing")
    return found["id"]


def create_session(lab, card_id):
    result = api(lab, "sessions", {
        "cardId": card_id, "title": "W7 限时信主局", "greetingIndex": 0, "ephemeral": False,
    })
    return result["session"]["id"]


def world_status(lab, session_id):
    return channel_call(lab, "world", {"action": "status", "sessionId": session_id})


def world_apply(lab, session_id, rule, subject, amount):
    status = world_status(lab, session_id)
    return channel_call(lab, "world", {
        "action": "apply", "sessionId": session_id, "scope": status["scope"],
        "rule": rule, "subject": subject, "amount": amount,
    })


def knowledge_action(lab, session_id, action, present, **fields):
    payload = {"action": action, "sessionId": session_id, "present": list(present)}
    payload.update(fields)
    return channel_call(lab, "worldKnowledge", payload)


def fork_session(lab, session_id):
    detail = api(lab, "sessions/detail?id=" + session_id)
    turns = detail.get("turns", [])
    if not turns:
        raise RuntimeError("missing_greeting_turn")
    result = api(lab, "sessions/fork", {"sessionId": session_id, "upToTurnId": turns[-1]["id"]})
    return result["session"]["id"]


def restart_same_db(lab):
    args = [lab.binary, "--data-dir", lab.tmp / "data"]
    lab.browser.close()
    _terminate(lab.proc)
    port = free_port()
    lab.env["WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"] = (
        f"--remote-debugging-port={port} --remote-debugging-address={HOST} --no-first-run "
        "--disable-background-networking --no-proxy-server")
    lab.proc = lab.viewer = lab.launch(*args)
    ws, lab.origin = wait_for(lab.proc, lambda: discover(lab.proc, port, True), "desktop restart")
    from ptdev.cdp import Browser
    lab.browser = lab.stack.enter_context(Browser(ws))
    lab.browser.until(
        "document.readyState==='complete' && !!document.querySelector('#appShell')?.dataset.theme",
        "shell restored after restart", 40)
    claim_operator(lab)


def query_rows(lab, sql, params=()):
    conn = sqlite3.connect((lab.tmp / "data" / "pi-tavern.db").as_uri() + "?mode=ro", uri=True)
    try:
        return conn.execute(sql, params).fetchall()
    finally:
        conn.close()


def world_events(lab, session_id):
    rows = query_rows(lab, "SELECT event_json FROM world_event WHERE session_id=? ORDER BY seq", (session_id,))
    return [json.loads(row[0]) for row in rows]


def delivered_effects(events):
    found = []
    for event in events:
        for effect in event.get("Effects") or []:
            if effect.get("Kind") == "letter.delivered":
                found.append({"subject": effect.get("Subject"), "minute": effect.get("Minute")})
    return found


def event_rules(events):
    return [event.get("Command", {}).get("Rule") for event in events]


def parse_sse(raw):
    events = []
    for line in raw.splitlines():
        if not line.startswith(b"data: "):
            continue
        item = line[6:].strip()
        if item == b"[DONE]":
            continue
        try:
            events.append(json.loads(item.decode("utf-8")))
        except Exception:
            continue
    types = [str(event.get("type", "")) for event in events]
    errors = [event for event in events if event.get("type") == "error"]
    return {"types": types, "hasDone": "done" in types, "hasError": bool(errors)}


def view_jobs_excerpt(text):
    match = re.search(r"<jobs>.*?</jobs>", text, re.S)
    return match.group(0)[:300] if match else ""


def strict_chat(lab, server, session_id, present, marker):
    before = len(server.snapshot())
    payload = {
        "sessionId": session_id,
        "content": marker,
        "strictView": True,
        "present": list(present),
    }
    code = ("(async()=>{try{const res=await window.__w7Channel.stream(%s);"
            "return {ok:true,status:res.status,body:await res.text()};}"
            "catch(e){return {ok:false,status:Number(e&&e.status)||0,error:String((e&&e.code)||e)};}})()"
            ) % json.dumps(payload, ensure_ascii=False)
    timeout, lab.browser.timeout = lab.browser.timeout, 180
    try:
        result = lab.browser.js(code)
    finally:
        lab.browser.timeout = timeout
    if not isinstance(result, dict) or not result.get("ok"):
        raise RuntimeError("strict_stream_%s_%s" % ((result or {}).get("status"),
                                                   str((result or {}).get("error"))[:80]))
    raw = str(result.get("body") or "").encode("utf-8")
    trailing = server.snapshot()[before:]
    posts = [record for record in trailing if record["method"] == "POST" and record["path"] == "/v1/chat/completions"]
    final = posts[-1] if posts else {"raw": "", "text": ""}
    return {
        "status": result["status"],
        "sse": parse_sse(raw),
        "requestCount": len(posts),
        "rawBody": final["raw"],
        "text": final["text"],
        "allBodies": "\n".join(record["raw"] for record in trailing),
        "allText": "\n".join(record["text"] for record in trailing),
    }


def has_public_delivery(text):
    return DELIVERED_JOB_MARKER in text


def snapshot_trajectory(lab, sid_a, sid_b, server_before, server_after, strict_results):
    status_a = world_status(lab, sid_a)
    status_b = world_status(lab, sid_b)
    events_a = world_events(lab, sid_a)
    events_b = world_events(lab, sid_b)
    return {
        "branchA": {
            "minute": status_a.get("minute"),
            "delivered": len(delivered_effects(events_a)),
            "returned": event_rules(events_a).count("letter.returned"),
            "jobs": [(job.get("id"), job.get("status")) for job in sorted(status_a.get("jobs", []), key=lambda j: j.get("id", ""))],
        },
        "branchB": {
            "minute": status_b.get("minute"),
            "delivered": delivered_effects(events_b),
            "deliveredRules": [event.get("Command", {}).get("Rule") for event in events_b],
            "jobs": [(job.get("id"), job.get("status")) for job in sorted(status_b.get("jobs", []), key=lambda j: j.get("id", ""))],
        },
        "localModelRequests": server_after - server_before,
        "strict": {
            "playerClerk": {
                "sentinelHit": SENTINEL in strict_results["playerClerk"]["rawBody"],
                "requestCount": strict_results["playerClerk"]["requestCount"],
            },
            "messenger": {
                "sentinelHit": SENTINEL in strict_results["messenger"]["allBodies"],
                "publicStatus": has_public_delivery(strict_results["messenger"]["text"]),
                "requestCount": strict_results["messenger"]["requestCount"],
            },
            "public": {
                "sentinelHit": SENTINEL in strict_results["public"]["allBodies"],
                "publicStatus": has_public_delivery(strict_results["public"]["text"]),
                "requestCount": strict_results["public"]["requestCount"],
            },
        },
    }


class Checks:
    def __init__(self):
        self.items = []

    def add(self, name, ok, detail=None):
        item = {"name": name, "ok": bool(ok)}
        if detail is not None:
            item["detail"] = detail
        self.items.append(item)

    def red(self):
        return [item["name"] for item in self.items if not item["ok"]]


@contextmanager
def w7_lab(binary, runtime):
    lab = Lab(binary, desktop=True)
    if runtime is None:
        with lab:
            yield lab
        return
    original = labmod.isolation_env

    def patched(root):
        env = original(root)
        env["PI_TAVERN_PI_RUNTIME"] = str(runtime)
        return env

    labmod.isolation_env = patched
    try:
        with lab:
            yield lab
    finally:
        labmod.isolation_env = original


def completion_count(server):
    return sum(1 for record in server.snapshot()
               if record["method"] == "POST" and record["path"] == "/v1/chat/completions")


def run_round(binary, runtime, mode, round_index):
    checks = Checks()
    facts = {"round": round_index, "mode": mode}
    server = W7Server()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with w7_lab(binary, runtime) as lab:
            claim_operator(lab)
            saved = configure(lab, mode, server.endpoint())
            if mode == "pi_rpc":
                pi = saved.get("pi") or {}
                checks.add("runtime_bundled_pi_rpc",
                           saved.get("effectiveRuntimeMode") == "pi_rpc"
                           and pi.get("source") == "bundled" and pi.get("available") is True,
                           {"effective": saved.get("effectiveRuntimeMode"),
                            "pi": {key: pi.get(key) for key in ("source", "available")}})
            else:
                checks.add("runtime_direct", saved.get("effectiveRuntimeMode") == "direct",
                           {"effective": saved.get("effectiveRuntimeMode")})
            card_id = import_card(lab)
            sid = create_session(lab, card_id)
            facts["card"] = CARD_NAME

            completions_before = completion_count(server)
            total_before = server.count()
            world_apply(lab, sid, "letter.left", LETTER_SUBJECT, 0)
            missing_scope = knowledge_rejection(lab, {
                "action": "recordFact", "sessionId": sid, "present": list(PUBLIC_PAIR),
                "factId": "letter.sealed.content", "subject": "letter",
                "predicate": "sealedContent", "value": SENTINEL,
            })
            checks.add("knowledge_write_omitting_scope_400",
                       missing_scope["rejected"] and missing_scope["status"] == 400
                       and missing_scope["error"] == "invalid_shape", missing_scope)
            initial_scope = knowledge_action(lab, sid, "inspect", PUBLIC_PAIR).get("scope")
            recorded = knowledge_action(lab, sid, "recordFact", PUBLIC_PAIR, scope=initial_scope,
                                        factId="letter.sealed.content", subject="letter",
                                        predicate="sealedContent", value=SENTINEL)
            rotated_scope = recorded.get("scope")
            old_scope = knowledge_rejection(lab, {
                "action": "recordFact", "sessionId": sid, "present": list(PUBLIC_PAIR),
                "scope": initial_scope,
                "factId": "letter.sealed.content", "subject": "letter",
                "predicate": "sealedContent", "value": SENTINEL,
            })
            checks.add("knowledge_write_reusing_old_scope_409",
                       old_scope["rejected"] and old_scope["status"] == 409
                       and old_scope["error"] == "stale_target"
                       and bool(rotated_scope) and rotated_scope != initial_scope,
                       {"status": old_scope["status"], "error": old_scope["error"],
                        "scopeRotated": rotated_scope != initial_scope})
            status0 = world_status(lab, sid)
            checks.add("minute0_letter_pending",
                       status0.get("minute") == 0
                       and any(job.get("id") == LETTER_SUBJECT and job.get("status") == "pending"
                               and job.get("dueAt") == 2880 for job in status0.get("jobs", [])),
                       {"minute": status0.get("minute"), "jobs": status0.get("jobs")})
            sealed = knowledge_action(lab, sid, "inspect", PUBLIC_PAIR)
            hidden = knowledge_action(lab, sid, "inspect", PUBLIC_MESSENGER)
            checks.add("sealed_sentinel_only_pair",
                       any(fact.get("value") == SENTINEL for fact in sealed.get("facts", []))
                       and SENTINEL not in json.dumps(hidden, ensure_ascii=False),
                       {"pairFacts": len(sealed.get("facts", [])), "messengerFacts": len(hidden.get("facts", []))})

            world_apply(lab, sid, "clock.advance", "", 1440)
            status1 = world_status(lab, sid)
            checks.add("minute1440_pending", status1.get("minute") == 1440 and not delivered_effects(world_events(lab, sid)),
                       {"minute": status1.get("minute")})
            sid_a = fork_session(lab, sid)
            sid_b = fork_session(lab, sid)
            checks.add("branches_are_distinct", sid_a != sid_b and sid_a != sid and sid_b != sid,
                       {"distinct": len({sid, sid_a, sid_b}) == 3})

            world_apply(lab, sid_a, "letter.returned", LETTER_SUBJECT, 0)
            world_apply(lab, sid_a, "clock.advance", "", 2880)
            world_apply(lab, sid_b, "clock.advance", "", 2880)
            completions_before_restart = completion_count(server)
            total_before_restart = server.count()
            checks.add("world_actions_zero_model_requests",
                       completions_before_restart == completions_before,
                       {"completions": completions_before_restart - completions_before,
                        "totalRequests": total_before_restart - total_before})
            checks.add("world_actions_zero_http_requests",
                       total_before_restart == total_before,
                       {"totalRequests": total_before_restart - total_before})

            events_a = world_events(lab, sid_a)
            events_b = world_events(lab, sid_b)
            status_a = world_status(lab, sid_a)
            status_b = world_status(lab, sid_b)
            checks.add("branch_a_recalled_no_delivery",
                       status_a.get("minute") == 4320
                       and len(delivered_effects(events_a)) == 0
                       and event_rules(events_a).count("letter.returned") == 1,
                       {"minute": status_a.get("minute"), "events": event_rules(events_a)})
            checks.add("branch_b_single_delivery_at_2880",
                       status_b.get("minute") == 4320
                       and delivered_effects(events_b) == [{"subject": LETTER_SUBJECT, "minute": 2880}],
                       {"minute": status_b.get("minute"), "delivered": delivered_effects(events_b)})

            restart_same_db(lab)
            completions_after_restart = completion_count(server)
            events_b_after = world_events(lab, sid_b)
            status_b_after = world_status(lab, sid_b)
            checks.add("restart_same_db_delivers_once",
                       completions_after_restart == completions_before
                       and delivered_effects(events_b_after) == [{"subject": LETTER_SUBJECT, "minute": 2880}]
                       and status_b_after.get("minute") == 4320,
                       {"minute": status_b_after.get("minute"),
                        "delivered": delivered_effects(events_b_after),
                        "newCompletions": completions_after_restart - completions_before})

            review_before = completion_count(server)
            detail_b = api(lab, "sessions/detail?id=" + sid_b)
            status_review = world_status(lab, sid_b)
            review_hidden = knowledge_action(lab, sid_b, "inspect", PUBLIC_MESSENGER)
            checks.add("review_after_reopen_zero_model_requests",
                       completion_count(server) == review_before
                       and status_review.get("minute") == 4320
                       and len(delivered_effects(world_events(lab, sid_b))) == 1
                       and SENTINEL not in json.dumps(review_hidden, ensure_ascii=False),
                       {"newCompletions": completion_count(server) - review_before,
                        "minute": status_review.get("minute"),
                        "turns": len(detail_b.get("turns", []))})

            strict_results = {}
            for key, present, marker in [
                ("playerClerk", PUBLIC_PAIR, "W7-STRICT-PAIR"),
                ("messenger", PUBLIC_MESSENGER, "W7-STRICT-MESSENGER"),
                ("public", PUBLIC_NONE, "W7-STRICT-PUBLIC"),
            ]:
                result = strict_chat(lab, server, sid_b, present, marker)
                strict_results[key] = result
                checks.add(f"strict_{key}_done",
                           result["status"] == 200 and result["requestCount"] == 1
                           and result["sse"]["hasDone"] and not result["sse"]["hasError"],
                           {"status": result["status"], "posts": result["requestCount"], "types": result["sse"]["types"]})
            checks.add("strict_pair_hits_sentinel",
                       SENTINEL in strict_results["playerClerk"]["rawBody"],
                       {"hit": SENTINEL in strict_results["playerClerk"]["rawBody"]})
            for key in ("messenger", "public"):
                result = strict_results[key]
                checks.add(f"strict_{key}_no_sentinel",
                           SENTINEL not in result["allBodies"] and SENTINEL not in result["allText"],
                           {"hit": SENTINEL in result["allBodies"]})
                checks.add(f"strict_{key}_public_delivery",
                           has_public_delivery(result["text"]) and has_public_delivery(result["allText"]),
                           {"jobs": view_jobs_excerpt(result["text"])})
            checks.add("strict_turns_no_world_side_effects",
                       world_status(lab, sid_b).get("minute") == 4320
                       and delivered_effects(world_events(lab, sid_b)) == [{"subject": LETTER_SUBJECT, "minute": 2880}],
                       {"delivered": delivered_effects(world_events(lab, sid_b))})

            facts["trajectory"] = snapshot_trajectory(
                lab, sid_a, sid_b, completions_before, completions_after_restart, strict_results)
            facts["requests"] = len(server.snapshot())
    except Exception as exc:
        frames = traceback.extract_tb(exc.__traceback__)
        where = ("%s:%d:%s" % (Path(frames[-1].filename).name, frames[-1].lineno, frames[-1].name)) if frames else ""
        return {"round": round_index, "mode": mode, "ok": False,
                "red": checks.red() + ["runtime_error"], "error": type(exc).__name__,
                "errorDetail": str(exc)[:120], "errorWhere": where, "checks": checks.items, "facts": facts}
    finally:
        server.shutdown()
        server.server_close()
    red = checks.red()
    return {"round": round_index, "mode": mode, "ok": not red, "red": red,
            "checks": checks.items, "facts": facts}


def resolve_runtime(raw):
    if not raw:
        return None
    path = Path(raw).resolve()
    if not path.is_dir():
        raise RuntimeError("runtime_dir_missing")
    return path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", required=True, help="isolated pi-tavern executable path")
    parser.add_argument("--runtime", default="", help="optional bundled Pi runtime directory; adds the local pi_rpc path")
    parser.add_argument("--rounds", type=int, default=DEFAULT_ROUNDS, help="repeat count per path")
    parser.add_argument("--desktop", action="store_true", help="drive WebView2 desktop; required for the operator channel")
    args = parser.parse_args()
    try:
        runtime = resolve_runtime(args.runtime)
    except Exception:
        print(json.dumps({"ok": False, "error": "runtime_dir_missing"}, separators=(",", ":")))
        return 2
    if not FIXTURE.is_file():
        print(json.dumps({"ok": False, "error": "fixture_missing"}, separators=(",", ":")))
        return 2
    if not args.desktop:
        print(json.dumps({"ok": False, "error": "desktop_required"}, separators=(",", ":")))
        return 2
    if args.rounds < 1:
        print(json.dumps({"ok": False, "error": "rounds_invalid"}, separators=(",", ":")))
        return 2
    modes = ["direct"] + (["pi_rpc"] if runtime is not None else [])
    results = []
    try:
        for mode in modes:
            rounds = [run_round(args.binary, runtime, mode, index)
                      for index in range(1, args.rounds + 1)]
            trajectories = [item["facts"].get("trajectory") for item in rounds]
            consistent = trajectories[0] is not None and all(item == trajectories[0] for item in trajectories)
            results.append({"mode": mode, "ok": all(item["ok"] for item in rounds) and consistent,
                            "consistent": consistent, "rounds": rounds})
    except Exception as exc:
        print(json.dumps({"ok": False, "error": type(exc).__name__}, separators=(",", ":")))
        return 2
    ok = bool(results) and all(item["ok"] for item in results) and len(results) == len(modes)
    print(json.dumps({"ok": ok, "rounds": args.rounds, "paths": results}, ensure_ascii=False, separators=(",", ":")))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
