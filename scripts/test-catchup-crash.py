#!/usr/bin/env python3
"""Desktop WebView2 crash-restart regression for direct catchup archiving.

Runs an isolated temporary ptdev root, one loopback synthetic provider and the
real WebView2 desktop trusted grant/composer flow. While the second tier-1
batch request is in flight, only the Lab-owned app process tree is killed.
A fresh desktop process then opens the same synthetic database. The test proves
the first committed chapter survives, the in-flight pending batch keeps its
quota reservation, restart sends no provider request and no main reply appears.
"""
import argparse
from contextlib import contextmanager
import http.server
import importlib.util
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import time

from ptdev import lab as labmod

spec = importlib.util.spec_from_file_location(
    "catchup", Path(__file__).with_name("test-catchup-live.py"))
c = importlib.util.module_from_spec(spec)
spec.loader.exec_module(c)

SENT = "PTCATCHCRASHSEND"


class CrashHandler(c.CaptureHandler):
    """Hold the second batch request open; delegate all other requests."""

    def do_POST(self):
        path = self.path.split("?", 1)[0]
        if path != "/v1/chat/completions":
            self.send_error(404)
            return
        length = int(self.headers.get("Content-Length", "0") or "0")
        raw = self.rfile.read(length)
        try:
            body = json.loads(raw.decode("utf-8"))
        except Exception:
            self.send_error(400)
            return
        text = c.request_text(body)
        if "chapter_card" in text:
            with self.server.lock:
                self.server.batch_seen += 1
                second = self.server.batch_seen == 2
                if second:
                    self.server.records.append({
                        "index": len(self.server.records),
                        "path": path,
                        "rawBytes": len(raw),
                        "inputTokens": (len(raw) + 2) // 3,
                        "text": text,
                        "isBatch": True,
                        "kind": "batch",
                        "model": body.get("model"),
                        "maxTokens": c.max_tokens(body),
                        "stream": bool(body.get("stream")),
                    })
            if second:
                self.server.second_seen.set()
                self.server.release_second.wait(30)
                return
        self.rfile = io.BytesIO(raw)
        super().do_POST()


class CrashServer(c.CaptureServer):
    def __init__(self):
        http.server.ThreadingHTTPServer.__init__(self, (c.HOST, 0), CrashHandler)
        self.records = []
        self.lock = threading.Lock()
        self.batch_seen = 0
        self.second_seen = threading.Event()
        self.release_second = threading.Event()


class CrashLab:
    """Minimal Lab-owned desktop process reusing one temporary data dir."""

    def __init__(self, binary, root):
        self.binary = Path(binary).resolve(strict=True)
        self.root = Path(root)
        self.tmp = self.root
        self.proc = None
        self.browser = None
        self.origin = ""
        self._runs = 0

    def _spawn(self, args, dbg=None):
        env = labmod.isolation_env(self.root)
        if dbg is not None:
            env["USERPROFILE"] = os.environ["USERPROFILE"]
            self._runs += 1
            env["WEBVIEW2_USER_DATA_FOLDER"] = str(self.root / f"webview-{self._runs}")
            flags = [
                f"--remote-debugging-port={dbg}",
                "--remote-debugging-address=127.0.0.1",
                "--no-first-run",
                "--disable-background-networking",
                "--no-proxy-server",
            ]
            env["WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS"] = " ".join(flags)
        self.proc = subprocess.Popen(
            list(map(str, args)),
            env=env,
            cwd=self.root,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )

    def bootstrap_web(self, endpoint):
        port = labmod.free_port()
        self.origin = f"http://{c.HOST}:{port}"
        self._spawn([self.binary, "--data-dir", self.root / "data", "--web", f"{c.HOST}:{port}"])
        labmod.wait_for(
            self.proc, lambda: labmod.owns_port(self.proc, port),
            "web listener not owned by lab")
        if not c.api(self, "health").get("ok"):
            raise RuntimeError("health_check_failed")
        c.configure(self, "direct", endpoint)
        saved = c.configure(self, "direct", endpoint)
        if saved.get("effectiveRuntimeMode") != "direct":
            raise RuntimeError("direct_config_failed")
        self.stop()

    def start_desktop(self):
        dbg = labmod.free_port()
        self._spawn([self.binary, "--data-dir", self.root / "data"], dbg)
        ws, origin = labmod.wait_for(
            self.proc, lambda: labmod.discover(self.proc, dbg, True),
            "no owned CDP target", timeout=60)
        self.origin = origin
        self.browser = labmod.Browser(ws)
        self.browser.call("Page.navigate", url=origin + "/?ptdev=ready")
        self.browser.until(
            "location.search==='?ptdev=ready' && document.readyState==='complete' "
            "&& !!document.querySelector('#appShell')?.dataset.theme",
            "desktop page ready", 40)

    def stop(self):
        if self.browser is not None:
            try:
                self.browser.close()
            except Exception:
                pass
            self.browser = None
        if self.proc is not None:
            labmod._terminate(self.proc)
            self.proc = None


CHARGES_SQL = (
    "SELECT ch.batch_no, ch.run_id, ch.tier, ch.grant_id, ch.scope, ch.epoch, "
    "ch.input_tokens, ch.output_tokens, ua.attempt, ua.purpose, ua.protocol, "
    "ua.status, ua.estimate_tokens, ua.input_tokens AS meter_input, "
    "ua.output_tokens AS meter_output, ua.cost_usd "
    "FROM catchup_charges ch LEFT JOIN usage_attempts ua "
    "ON ua.session_id=ch.session_id AND ua.run_id=ch.run_id AND ua.attempt=1 "
    "WHERE ch.session_id=? ORDER BY ch.batch_no")

GRANT_SQL = (
    "SELECT id, session_id, scope, epoch, expires_at, calls, batch_input, batch_output, "
    "total_input, revoked, calls_used, input_used FROM catchup_grants WHERE session_id=? ORDER BY id")


def snapshot(db_path, sid):
    return {
        "chapters": c.query_rows(
            db_path,
            "SELECT chapter_index, start_floor, end_floor, title, summary, pinned "
            "FROM session_chapters WHERE session_id=? ORDER BY chapter_index", (sid,)),
        "charges": c.query_rows(db_path, CHARGES_SQL, (sid,)),
        "attempts": c.query_rows(
            db_path,
            "SELECT run_id, attempt, purpose, protocol, status, estimate_tokens, "
            "input_tokens, output_tokens, cost_usd FROM usage_attempts "
            "WHERE session_id=? ORDER BY run_id, attempt", (sid,)),
        "grant": c.query_rows(db_path, GRANT_SQL, (sid,)),
        "results": c.query_rows(db_path, "SELECT run_id FROM catchup_results ORDER BY run_id"),
        "turns": c.query_rows(
            db_path, "SELECT role, content FROM turns WHERE session_id=? ORDER BY id", (sid,)),
    }


def integrity(db_path):
    checked = c.query_rows(db_path, "PRAGMA integrity_check")
    fks = c.query_rows(db_path, "PRAGMA foreign_key_check")
    ok = checked == [{"integrity_check": "ok"}] and fks == []
    return ok, {"integrity": checked, "foreignKeys": fks}


def run_direct(binary, server):
    checks = []
    facts = {}
    red = []

    def check(name, ok, detail=None):
        item = {"name": name, "ok": bool(ok)}
        if detail is not None:
            item["detail"] = detail
        checks.append(item)
        if not ok:
            print(name, file=sys.stderr)
            red.append(name)

    with tempfile.TemporaryDirectory(prefix="ptcatchup-crash-") as root:
        lab = CrashLab(binary, root)
        try:
            lab.bootstrap_web(server.endpoint())
            lab.start_desktop()
            card_id = c.make_card(lab)
            sid = c.create_session(lab, card_id)
            browser = lab.browser
            browser.call("Page.reload")
            browser.until(
                "document.readyState==='complete' && !!document.querySelector('#appShell')?.dataset.theme",
                "configured desktop shell reloaded", 30)
            c.open_fixture(browser, {
                "name": "catchup", "title": c.SESSION_TITLE, "marker": "PTCATCHF065"})
            detail0 = c.api(lab, "sessions/detail?id=" + sid)
            check("fixture_floors_ready",
                  len(detail0.get("turns", [])) == c.FLOORS
                  and detail0.get("turns", [{}])[0].get("content") == c.floor_text(1)
                  and detail0.get("turns", [{}, {}])[1].get("content") == c.floor_text(2),
                  {"turns": len(detail0.get("turns", []))})
            if red:
                return {"checks": checks, "ok": False, "red": red, "facts": facts}

            db_path = Path(root) / "data" / "pi-tavern.db"
            c.open_memory_panel(browser)
            c.wait_status(browser, browser.until, "尚未授权（默认关闭）", "catchup initially disabled", 20)
            browser.until(
                "document.querySelector('#btnCatchupGrant') && !document.querySelector('#btnCatchupGrant').disabled",
                "grant button enabled", 15)
            c.trusted_click(browser, "#btnCatchupGrant")
            c.wait_status(
                browser, browser.until,
                f"已授权：剩余 {c.LIMITS['calls']} 次 / {c.LIMITS['totalInput']} tokens",
                "catchup grant activated", 25)
            grants = c.query_rows(db_path, GRANT_SQL, (sid,))
            grant = grants[0] if grants else {}
            check("grant_row_created_once",
                  len(grants) == 1 and grant.get("session_id") == sid
                  and grant.get("calls_used") == 0 and grant.get("input_used") == 0
                  and grant.get("revoked") == 0,
                  {k: grant.get(k) for k in ("calls", "calls_used", "input_used", "revoked")})

            c.send_from_composer(browser, SENT)
            got_second = server.second_seen.wait(90)
            check("second_batch_request_in_flight", got_second, {"batchSeen": server.batch_seen})
            if not got_second:
                return {"checks": checks, "ok": False, "red": red, "facts": facts}

            charges = c.wait_rows(
                db_path, CHARGES_SQL, (sid,),
                lambda rows: len(rows) >= 2 and any(r.get("status") == "pending" for r in rows),
                timeout=15)
            check("two_batches_reserved_before_kill",
                  len(charges) == 2 and charges[0].get("status") == "success"
                  and charges[1].get("status") == "pending"
                  and charges[1].get("input_tokens", 0) > 0,
                  {"batches": [(r.get("batch_no"), r.get("status")) for r in charges]})

            records = server.snapshot()
            first_batch = c.parse_batch(records[0]["text"]) if records else None
            check("first_batch_record_matches_plan",
                  len(records) == 2 and first_batch is not None
                  and first_batch["first"] == 1
                  and first_batch["last"] - first_batch["first"] + 1 == c.CHUNK_TURNS,
                  {"records": len(records),
                   "range": [first_batch["first"], first_batch["last"]] if first_batch else None})
            check("no_main_request_before_kill",
                  len(records) == 2 and all(r.get("kind") == "batch" for r in records),
                  {"kinds": [r.get("kind") for r in records]})

            op = c.query_rows(db_path, 'SELECT operation_id FROM catchup_cursors WHERE session_id=?', (sid,))[0]['operation_id']
            receipt = 'turn/transactions?sessionId=' + sid + '&runId=send_' + op
            progress = c.api(lab, receipt)['transactions'][0]
            check('cursor_still_pending', progress.get('status') == 'staging' and progress.get('archived') == 1
                  and progress.get('batches') == 2 and 'turnId' not in progress, {})
            check('cursor_wrong_session_hidden', not c.api(lab, receipt.replace(sid, 'unrelated', 1))['transactions'], {})
            pre = snapshot(db_path, sid)
            chapters_pre = pre["chapters"]
            check("first_chapter_committed_before_kill",
                  len(chapters_pre) == 1 and first_batch is not None
                  and chapters_pre[0].get("start_floor") == first_batch["first"]
                  and chapters_pre[0].get("end_floor") == first_batch["last"]
                  and chapters_pre[0].get("summary") == "SHORT_SUMMARY"
                  and chapters_pre[0].get("pinned") == 1,
                  {"chapters": chapters_pre})
            ok_integrity, detail = integrity(db_path)
            check("integrity_before_kill", ok_integrity, detail)

            # Kill only the Lab-owned app tree while batch two is still held.
            lab.stop()
            server.release_second.set()
            time.sleep(0.4)
            ok_killed, detail_killed = integrity(db_path)
            check("integrity_after_kill", ok_killed, detail_killed)

            # Reopen the same synthetic database in a fresh desktop process.
            lab = CrashLab(binary, root)
            lab.start_desktop()
            records_before_restart = server.snapshot()
            final = c.api(lab, receipt + '&after=' + str(progress['seq']))['transactions'][0]
            check('cursor_closed_on_restart', final.get('status') == 'revoked' and final.get('archived') == 1
                  and final.get('batches') == 2 and 'turnId' not in final, {})
            check('cursor_no_duplicate', not c.api(lab, receipt + '&after=' + str(final['seq']))['transactions'], {})
            detail_restart = c.api(lab, "sessions/detail?id=" + sid)
            check("restart_opens_same_session",
                  detail_restart.get("session", {}).get("id") == sid
                  and len(detail_restart.get("turns", [])) == c.FLOORS + 1
                  and detail_restart.get("turns", [{}])[-1].get("content") == SENT,
                  {"session": detail_restart.get("session", {}).get("id"),
                   "turns": len(detail_restart.get("turns", []))})
            time.sleep(3.0)
            records_after_restart = server.snapshot()
            delta = records_after_restart[len(records_before_restart):]
            check("restart_no_automatic_provider_request", len(delta) == 0,
                  {"newRequests": len(delta), "kinds": [r.get("kind") for r in delta]})
            check("no_main_request_ever",
                  len(records_after_restart) == 2
                  and all(r.get("kind") == "batch" for r in records_after_restart),
                  {"records": len(records_after_restart),
                   "kinds": [r.get("kind") for r in records_after_restart]})

            post = snapshot(db_path, sid)
            chapters = post["chapters"]
            check("first_chapter_preserved",
                  chapters == chapters_pre and len(chapters) == 1
                  and chapters[0].get("start_floor") == first_batch["first"]
                  and chapters[0].get("end_floor") == first_batch["last"]
                  and chapters[0].get("summary") == "SHORT_SUMMARY"
                  and chapters[0].get("pinned") == 1,
                  {"chapters": chapters})
            chapters_api = c.api(lab, "sessions/chapters?id=" + sid).get("chapters", [])
            check("restart_api_chapters_match",
                  [(ch.get("startFloor"), ch.get("endFloor"), ch.get("pinned"), ch.get("summary"))
                   for ch in chapters_api]
                  == [(first_batch["first"], first_batch["last"], True, "SHORT_SUMMARY")],
                  {"chapters": len(chapters_api)})
            charges_post = post["charges"]
            pending = [r for r in charges_post if r.get("status") == "pending"]
            check("pending_batch_retained",
                  len(charges_post) == 2 and len(pending) == 1
                  and pending[0].get("batch_no") == 2 and pending[0].get("tier") == 1
                  and charges_post[0].get("status") == "success",
                  {"batches": [(r.get("batch_no"), r.get("status")) for r in charges_post]})
            grant_post = post["grant"][0] if post["grant"] else {}
            charge_input = sum(int(r.get("input_tokens", 0) or 0) for r in charges_post)
            check("grant_quota_not_refunded",
                  post["grant"] == pre["grant"]
                  and grant_post.get("calls_used") == 2
                  and grant_post.get("input_used") == charge_input
                  and charge_input > int(charges_post[0].get("input_tokens", 0) or 0)
                  and grant_post.get("revoked") == 0,
                  {"callsUsed": grant_post.get("calls_used"),
                   "inputUsed": grant_post.get("input_used"), "chargeInput": charge_input})
            check("pending_attempt_not_zero_cost",
                  len(post["attempts"]) == 2
                  and any(a.get("run_id") == charges_post[1].get("run_id")
                          and a.get("status") == "pending"
                          and a.get("purpose") == "rollup"
                          and a.get("protocol") == "chat"
                          and 0 < a.get("estimate_tokens") == records[1]["inputTokens"] <= charges_post[1]["input_tokens"]
                          and a.get("cost_usd") is None for a in post["attempts"]),
                  {"attempts": [(a.get("run_id"), a.get("status"), a.get("estimate_tokens"))
                                for a in post["attempts"]]})
            check("single_batch_receipt_kept",
                  len(post["results"]) == 1
                  and post["results"][0].get("run_id") == charges_post[0].get("run_id"),
                  {"results": post["results"]})
            turns = post["turns"]
            check("restart_keeps_user_turn_without_main_reply",
                  len(turns) == c.FLOORS + 1
                  and turns[-1].get("role") == "user" and turns[-1].get("content") == SENT
                  and not any(t.get("content") == c.MAIN_REPLY for t in turns)
                  and turns == pre["turns"],
                  {"turns": len(turns), "lastRole": turns[-1].get("role") if turns else None})
            check("restart_state_unchanged", post == pre,
                  {"chapters": len(post["chapters"]), "charges": len(post["charges"]),
                   "attempts": len(post["attempts"])})
            ok_post, detail_post = integrity(db_path)
            check("integrity_after_restart", ok_post, detail_post)
            facts.update({
                "batch1": [first_batch["first"], first_batch["last"]],
                "requestsTotal": len(records_after_restart),
                "requestsAfterRestart": len(delta),
                "callsUsed": grant_post.get("calls_used"),
                "inputUsed": grant_post.get("input_used"),
                "pendingBatches": len(pending),
            })
        finally:
            lab.stop()
    return {"checks": checks, "ok": not red, "red": red, "facts": facts}


@contextmanager
def resolve_binary(binary):
    if binary:
        yield str(Path(binary).resolve(strict=True))
        return
    with tempfile.TemporaryDirectory(prefix="ptcatchup-crash-build-") as temp:
        exe = Path(temp) / "pi-tavern.exe"
        subprocess.run(
            ["go", "build", "-o", str(exe), "./cmd/pi-tavern"],
            env=dict(os.environ, CGO_ENABLED="0"), cwd=labmod.ROOT, check=True)
        yield str(exe)


def main():
    parser = argparse.ArgumentParser(
        description="Desktop WebView2 catchup crash-restart live regression")
    parser.add_argument(
        "--binary", default="",
        help="isolated pi-tavern desktop exe; builds a temp exe when omitted")
    args = parser.parse_args()
    server = CrashServer()
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        with resolve_binary(args.binary) as binary:
            result = run_direct(binary, server)
    except Exception as exc:
        print(json.dumps({"ok": False, "error": type(exc).__name__}, separators=(",", ":")))
        return 2
    finally:
        server.release_second.set()
        server.shutdown()
        server.server_close()
    print(json.dumps(result, ensure_ascii=False, separators=(",", ":")))
    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    sys.exit(main())
