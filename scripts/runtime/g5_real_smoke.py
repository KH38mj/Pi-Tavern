"""G5 real-model fixed-sample smoke against the packaged exe (Windows).

Runs isolated: temporary data dir, bundled runtime auto-discovery (no PI_* env override),
provider credentials copied in-memory from the local Pi provider profile into the isolated
data/pi/models.json and never printed or committed.

Scenarios (Pi RPC, model one/deepseek-flash【神秘】): short stream, long stream, tool call,
stop mid-stream, failure recovery, regenerate twice, cross-session isolation. Then a direct
mode retest with an OpenAI-compatible provider profile (default: one / deepseek-flash【神秘】).

Usage: python scripts/runtime/g5_real_smoke.py [--profile one] [--direct-profile chenxing]
"""
from __future__ import annotations

import argparse
import http.client
import json
import os
import shutil
import socket
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
EXE = ROOT / "dist/pi-tavern-dev.exe"
WORK = ROOT / "dist/tmp-g5real"
MODEL = "one/deepseek-flash【神秘】"
DIRECT_MODEL = "deepseek-flash【神秘】"


def free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def api(base: str, path: str, data: dict | None = None, timeout: float = 30):
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(base + "/api/" + path, body, headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=timeout) as res:
        return json.load(res)


def load_profile(name: str) -> dict:
    path = Path(os.environ["USERPROFILE"]) / ".pi/agent/provider-profiles.json"
    profiles = json.loads(path.read_text("utf8"))["profiles"]
    return profiles[name]


def env_clean() -> dict:
    return {k: v for k, v in os.environ.items() if k not in ("PI_TAVERN_PI_RUNTIME", "PI_TAVERN_PI_BIN", "PI_CODING_AGENT_DIR")}


class Server:
    def __init__(self, data_dir: Path):
        self.data_dir = data_dir
        self.port = free_port()
        self.base = f"http://127.0.0.1:{self.port}"
        self.proc = subprocess.Popen(
            [str(EXE), "--web", f"127.0.0.1:{self.port}", "--data-dir", str(data_dir)],
            env=env_clean(), stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        end = time.time() + 15
        while time.time() < end:
            try:
                api(self.base, "health", timeout=2)
                return
            except Exception:
                time.sleep(0.2)
        raise RuntimeError("server did not become healthy")

    def close(self):
        subprocess.run(["taskkill", "/PID", str(self.proc.pid), "/T", "/F"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(0.5)


def stream(base: str, payload: dict, stop_after_first_delta: bool = False, timeout: float = 180) -> dict:
    """POST /api/chat/stream and collect SSE events. Optionally abort right after the first delta."""
    host_port = base.split("//", 1)[1]
    conn = http.client.HTTPConnection(host_port, timeout=timeout)
    conn.request("POST", "/api/chat/stream", body=json.dumps(payload).encode(), headers={"Content-Type": "application/json"})
    res = conn.getresponse()
    started = time.time()
    first_delta_at = None
    events = []
    aborted = False
    while True:
        line = res.readline()
        if not line:
            break
        text = line.decode("utf8", "replace").strip()
        if not text.startswith("data:"):
            continue
        data = text[5:].strip()
        if data == "[DONE]":
            break
        try:
            ev = json.loads(data)
        except Exception:
            continue
        events.append(ev)
        if ev.get("type") == "delta" and first_delta_at is None:
            first_delta_at = time.time()
            if stop_after_first_delta:
                aborted = True
                break
    finished = time.time()
    try:
        conn.close()
    except Exception:
        pass
    deltas = [e.get("delta", "") for e in events if e.get("type") == "delta"]
    usage = next((e for e in events if e.get("type") == "usage"), None)
    done = next((e for e in events if e.get("type") == "done"), None)
    error = next((e.get("error") for e in events if e.get("type") == "error"), None)
    return {
        "text": "".join(deltas), "delta_count": len(deltas), "usage": usage, "done": bool(done),
        "error": error, "aborted": aborted, "events": events,
        "first_delta_s": round(first_delta_at - started, 2) if first_delta_at else None,
        "total_s": round(finished - started, 2),
    }


def detail(base: str, sid: str) -> dict:
    return api(base, f"sessions/detail?id={sid}")


def new_session(base: str, title: str) -> str:
    return api(base, "sessions", {"cardId": "__scratch__", "title": title, "ephemeral": False})["session"]["id"]


def write_pi_models(data_dir: Path, profile_name: str, model_ids: list[str]):
    prof = load_profile(profile_name)
    models = [m for m in prof.get("models", []) if m.get("id") in model_ids] or [{"id": model_ids[0]}]
    out = {"providers": {profile_name: {
        "baseUrl": prof["baseUrl"], "api": prof.get("api", "openai-responses"), "apiKey": prof["apiKey"], "models": models,
    }}}
    pi_dir = data_dir / "pi"
    pi_dir.mkdir(parents=True, exist_ok=True)
    (pi_dir / "models.json").write_text(json.dumps(out, ensure_ascii=False), encoding="utf8")


def summarize(res: dict) -> dict:
    return {k: res[k] for k in ("delta_count", "done", "error", "aborted", "first_delta_s", "total_s", "usage")}


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--profile", default="one")
    parser.add_argument("--direct-profile", default="one")
    args = parser.parse_args()
    if hasattr(sys.stdout, "reconfigure"):
        sys.stdout.reconfigure(encoding="utf-8", errors="replace")
    if not (EXE.is_file() and (ROOT / "dist/runtime/windows-x64/pi-1.3.0-node-22.21.0/manifest.json").is_file()):
        print("missing exe or bundled runtime", file=sys.stderr)
        return 2
    if WORK.exists():
        shutil.rmtree(WORK, ignore_errors=True)
    WORK.mkdir(parents=True)
    results = {}
    try:
        # ---------- Pi RPC via packaged exe ----------
        data = WORK / "data-pi"
        write_pi_models(data, args.profile, ["deepseek-flash【神秘】"])
        srv = Server(data)
        try:
            api(srv.base, "settings", {"runtimeMode": "pi_rpc", "runtimeSource": "auto", "runtimePolicyVersion": 1,
                                        "defaultModel": MODEL, "models": [MODEL], "magicContextEnabled": False})
            status = api(srv.base, "pi/status")["pi"]
            assert status["available"] and status["source"] == "bundled", status
            results["runtime"] = {k: status.get(k) for k in ("source", "version", "nodeVersion", "effectiveRuntimeMode")}

            # 1. short stream
            sid = new_session(srv.base, "G5 Short")
            r = stream(srv.base, {"sessionId": sid, "content": "只回复四个字：真实正常"})
            d = detail(srv.base, sid)
            assert not r["error"] and r["done"] and "真实正常" in r["text"], summarize(r) | {"text": r["text"][:80]}
            assert len(d["turns"]) == 2 and d["turns"][-1]["content"] == r["text"], [t["content"][:40] for t in d["turns"]]
            results["short"] = summarize(r) | {"reply": r["text"][:40], "turns": len(d["turns"])}

            # 2. long stream
            sid_long = new_session(srv.base, "G5 Long")
            r = stream(srv.base, {"sessionId": sid_long, "content": "请写一段约300字的中文短文，主题是海边的灯塔，不要用列表或标题。"})
            d = detail(srv.base, sid_long)
            assert not r["error"] and r["done"] and len(r["text"]) >= 150, summarize(r) | {"len": len(r["text"])}
            assert d["turns"][-1]["content"] == r["text"], "long reply persisted content differs from stream"
            results["long"] = summarize(r) | {"chars": len(r["text"]), "turns": len(d["turns"])}

            # 3. tool call (update_vars)
            sid_tool = new_session(srv.base, "G5 Tool")
            api(srv.base, "sessions/vars", {"sessionId": sid_tool, "varsJson": json.dumps({"stat_data": {"affinity": 1}})})
            r = stream(srv.base, {"sessionId": sid_tool, "content": "请调用 update_vars 工具，把 affinity 设为 42（patch 为 {\"affinity\":42}），完成后只回复：已设置。"})
            d = detail(srv.base, sid_tool)
            vars_json = json.loads(d["session"]["varsJson"])
            tool_events = [e.get("toolName") for e in r["events"] if e.get("type") == "tool_trace"]
            affinity = vars_json.get("affinity")
            results["tool"] = summarize(r) | {"reply": r["text"][:40], "affinity": affinity, "tool_events": tool_events}
            assert "update_vars" in tool_events and affinity == 42, results["tool"]

            # 4. stop mid-stream
            sid_stop = new_session(srv.base, "G5 Stop")
            r = stream(srv.base, {"sessionId": sid_stop, "content": "请写一篇约600字的中文短文，主题是秋天的火车站。"}, stop_after_first_delta=True)
            assert r["aborted"], summarize(r)
            time.sleep(2.5)
            d = detail(srv.base, sid_stop)
            assert len(d["turns"]) == 1 and d["turns"][0]["role"] == "user", [(t["role"], t["content"][:20]) for t in d["turns"]]
            api(srv.base, "health")
            results["stop"] = summarize(r) | {"turns_after_stop": len(d["turns"])}

            # 5. regenerate twice on the stopped session
            r1 = stream(srv.base, {"sessionId": sid_stop, "regenerate": True})
            d1 = detail(srv.base, sid_stop)
            assert not r1["error"] and r1["done"] and len(d1["turns"]) == 2 and d1["turns"][-1]["role"] == "assistant", summarize(r1)
            r2 = stream(srv.base, {"sessionId": sid_stop, "regenerate": True})
            d2 = detail(srv.base, sid_stop)
            assert not r2["error"] and r2["done"] and len(d2["turns"]) == 2 and d2["turns"][-1]["content"] == r2["text"] != r1["text"], summarize(r2)
            results["regenerate"] = {"first": summarize(r1) | {"chars": len(r1["text"])}, "second": summarize(r2) | {"chars": len(r2["text"])}, "turns": len(d2["turns"])}

            # 6. failure recovery: bad model then good model
            sid_fail = new_session(srv.base, "G5 Fail")
            rf = stream(srv.base, {"sessionId": sid_fail, "content": "只回复：恢复", "model": "one/no-such-model-xyz"})
            assert rf["error"] or not rf["done"], summarize(rf)
            rg = stream(srv.base, {"sessionId": sid_fail, "content": "只回复：恢复", "model": MODEL})
            dg = detail(srv.base, sid_fail)
            assert not rg["error"] and rg["done"] and "恢复" in rg["text"], summarize(rg) | {"text": rg["text"][:40]}
            results["failure_recovery"] = {"bad_model": summarize(rf), "recovered": summarize(rg) | {"reply": rg["text"][:30]}, "turns": len(dg["turns"])}

            # 7. cross-session isolation
            before = detail(srv.base, sid)["turns"]
            sid_b = new_session(srv.base, "G5 CrossB")
            rb = stream(srv.base, {"sessionId": sid_b, "content": "只回复两个字：乙好"})
            after = detail(srv.base, sid)["turns"]
            db_ = detail(srv.base, sid_b)["turns"]
            assert not rb["error"] and rb["done"] and len(after) == len(before) and len(db_) == 2, summarize(rb)
            results["cross_session"] = {"reply": rb["text"][:30], "a_turns_unchanged": len(after) == len(before), "b_turns": len(db_)}
        finally:
            srv.close()

        # ---------- direct mode retest ----------
        dd = WORK / "data-direct"
        prof = load_profile(args.direct_profile)
        srv = Server(dd)
        try:
            api(srv.base, "settings", {"runtimeMode": "direct", "providerType": "openai", "baseUrl": prof["baseUrl"],
                                        "apiKey": prof["apiKey"], "defaultModel": DIRECT_MODEL, "models": [DIRECT_MODEL],
                                        "magicContextEnabled": False})
            s = api(srv.base, "settings")
            assert s.get("effectiveRuntimeMode") == "direct" or s.get("runtimeMode") == "direct", {k: s.get(k) for k in ("runtimeMode", "effectiveRuntimeMode")}
            sid_d = new_session(srv.base, "G5 Direct")
            rd = stream(srv.base, {"sessionId": sid_d, "content": "只回复四个字：直连正常"})
            ddd = detail(srv.base, sid_d)
            results["direct"] = summarize(rd) | {"model": DIRECT_MODEL, "reply": rd["text"][:40], "turns": len(ddd["turns"])}
            assert not rd["error"] and rd["done"] and "直连正常" in rd["text"], results["direct"]
        finally:
            srv.close()
        print(json.dumps(results, ensure_ascii=False, indent=2))
        print("G5_REAL_SMOKE_PASS")
        return 0
    except Exception as exc:
        print(json.dumps(results, ensure_ascii=False, indent=2))
        print("G5_REAL_SMOKE_FAIL:", repr(exc))
        return 1
    finally:
        shutil.rmtree(WORK, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
