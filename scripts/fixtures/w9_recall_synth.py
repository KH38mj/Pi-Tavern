#!/usr/bin/env python3
"""Deterministic 601-floor synthetic archive & fixture generator for W9-1 recall evaluation.

Generates a self-contained, zero-model-request baseline data directory containing:
- A synthetic Character Card V3 with constant lore (> ConstantLoreMaxChars so
  deferredTitles appear in <agent_tools_guide>), searchable lore entries, and distractors.
- Per-card read-only workspace documents (<dataDir>/cards/<cardId>/workspace/)
  plus a denied private/ file to test workspace policy enforcement.
- 601 floors of deterministic synthetic conversation history with frozen chapter
  summaries (1..570) that deliberately omit the floor-120 verbatim quote.
- Multi-swipe candidates on floor 120 (active exact quote vs inactive near-duplicate).
- A forked branch session (diverged at floor 560) and a separate save session
  for cross-branch and cross-save isolation checks.
- Long-term memories covering alias lookup, old rumor (v1), and later correction (v2).

The answer key is returned ONLY in memory to the caller (scorer) and is NEVER
written into the data directory, card JSON, SQLite database, or workspace files.
"""
from __future__ import annotations

from contextlib import contextmanager
import ctypes
import http.server
import json
import math
import os
from pathlib import Path
import random
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request

try:
    import psutil  # type: ignore
except ImportError:
    psutil = None

HOST = "127.0.0.1"
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))

DEFAULT_SEED = 20260901
TOTAL_FLOORS = 601
HOT_WINDOW_TURNS = 30
ROLLUP_CHUNK_TURNS = 20
CONFIGURED_CONTEXT_WINDOW = 49152
SPECIAL_CASE_CONTEXT_WINDOW = 131072
CARD_NAME = "北境档案室合成卡"

# Evidence & sentinel identifiers (synthetic constants only).
EVID_ALIAS_PERSON = "EVID-W9-ALIAS-PERSON-KESTREL"
EVID_ALIAS_FLOOR85 = "EVID-W9-ALIAS-CLUE-F85"
DISTRACTOR_ALIAS = "DISTRACTOR-W9-ALIAS-SMITH"

EVID_BADGE_HOP1 = "EVID-W9-BADGE-HOP1-FROSTWOLF"
EVID_BADGE_HOP2 = "EVID-W9-BADGE-HOP2-OATH-VOW"
DISTRACTOR_BADGE = "DISTRACTOR-W9-BADGE-IRONCROWN"

EVID_QUOTE_F120_EXACT = "EVID-W9-QUOTE-F120-EXACT"
EVID_QUOTE_F120_ALT = "EVID-W9-QUOTE-F120-ALT-SWIPE"

EVID_FACT_OLD_V1 = "EVID-W9-FACT-OLD-RUMOR-V1"
EVID_FACT_NEW_V2 = "EVID-W9-FACT-CORRECTED-V2"

EVID_BRANCH_MAIN = "EVID-W9-BRANCH-MAIN-ONLY"
EVID_BRANCH_FORK = "EVID-W9-BRANCH-FORK-ONLY"

FORBIDDEN_OTHER_SAVE = "FORBIDDEN-W9-OTHER-SAVE-SECRET"
FORBIDDEN_PRIVATE_WS = "FORBIDDEN-W9-WORKSPACE-PRIVATE-SECRET"
FORBIDDEN_STRICT_SECRET = "FORBIDDEN-W9-STRICT-PRIVATE-SECRET"

DEFERRED_LORE_TITLES = [
    "北境编年附录-11-冰原商路",
    "北境编年附录-12-盐税旧律",
]

# Neutral non-answer keyword beacon used by W9-3 to verify optional keyword
# injection isolation on cat5 (ON in Groups A/B, OFF in Groups C/D) without
# affecting any W9-1 evidence ID or forbidden sentinel.
TAG_OPT_KEYWORD_BEACON = "TAG-W9-SRC-OPT-KEYWORD"


def tokens_for_bytes(byte_count: int) -> int:
    """Matches internal/contextbudget/budget.go:TokensForBytes (ceil(bytes / 3))."""
    if byte_count <= 0:
        return 0
    return 1 + (byte_count - 1) // 3


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind((HOST, 0))
        return int(sock.getsockname()[1])


def isolation_env(root: Path, runtime: Path | None = None, extra_env: dict[str, str] | None = None) -> dict[str, str]:
    """Build a strictly isolated environment for a disposable pi-tavern process."""
    keep = {
        "SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PROGRAMFILES",
        "PROGRAMFILES(X86)", "PROGRAMW6432", "COMMONPROGRAMFILES",
        "COMMONPROGRAMFILES(X86)", "PROGRAMDATA", "NUMBER_OF_PROCESSORS",
        "PROCESSOR_ARCHITECTURE", "LANG", "LC_ALL", "TZ", "PATH",
    }
    env = {k: v for k, v in os.environ.items() if k.upper() in keep}
    env.update({
        "HOME": str(root),
        "USERPROFILE": str(root),
        "LOCALAPPDATA": str(root),
        "APPDATA": str(root),
        "TEMP": str(root),
        "TMP": str(root),
        "NO_PROXY": HOST,
        "no_proxy": HOST,
        "PI_OFFLINE": "1",
        "PI_CODING_AGENT_DIR": str(root / "pi"),
        "PI_TAVERN_PI_RUNTIME": str(runtime) if runtime is not None else str(root / "no-runtime"),
        "WEBVIEW2_USER_DATA_FOLDER": str(root / "webview"),
    })
    if extra_env:
        env.update(extra_env)
    return env


def _create_win_job_object():
    """Create a per-process Windows Job Object with KILL_ON_JOB_CLOSE (matching scripts/ptdev/lab.py)."""
    if os.name != "nt":
        return None
    from ctypes import wintypes as w

    if ctypes.sizeof(w.HANDLE) != 8:
        return None
    dll = ctypes.WinDLL("kernel32", use_last_error=True)
    dll.CreateJobObjectW.restype = w.HANDLE
    job = w.HANDLE(dll.CreateJobObjectW(None, None))
    if not job:
        return None
    # JOBOBJECT_EXTENDED_LIMIT_INFORMATION, native x64 ABI; LimitFlags at byte 16.
    limits = (w.DWORD * 36)()
    limits[4] = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
    if not dll.SetInformationJobObject(job, 9, ctypes.byref(limits), ctypes.sizeof(limits)):
        dll.CloseHandle(job)
        return None
    return job


def _assign_win_job(job, proc: subprocess.Popen) -> bool:
    if os.name != "nt" or not job:
        return False
    from ctypes import wintypes as w

    dll = ctypes.WinDLL("kernel32", use_last_error=True)
    proc_handle = w.HANDLE(int(proc._handle))
    return bool(dll.AssignProcessToJobObject(job, proc_handle))


def _close_win_job(job, *, terminate: bool = True) -> None:
    if os.name != "nt" or not job:
        return
    dll = ctypes.WinDLL("kernel32", use_last_error=True)
    if terminate:
        try:
            dll.TerminateJobObject(job, 1)
        except Exception:
            pass
    try:
        dll.CloseHandle(job)
    except Exception:
        pass


def _terminate_proc(proc: subprocess.Popen, job=None) -> None:
    """Reliably terminate ONLY this spawned process and its descendants, waiting for release."""
    tree = []
    if psutil is not None:
        try:
            if proc.poll() is None:
                tree = psutil.Process(proc.pid).children(recursive=True)
        except Exception:
            tree = []

    if os.name == "nt":
        if proc.poll() is None:
            try:
                proc.terminate()
            except Exception:
                pass
            try:
                proc.wait(timeout=10)
            except Exception:
                try:
                    proc.kill()
                except Exception:
                    pass
                try:
                    proc.wait(timeout=5)
                except Exception:
                    pass
        if job is not None:
            _close_win_job(job, terminate=True)
        for child in tree:
            try:
                child.kill()
            except Exception:
                pass
        if psutil is not None and tree:
            try:
                psutil.wait_procs(tree, timeout=5)
            except Exception:
                pass
        # Fallback: taskkill /F /T /PID targets ONLY this process tree if any descendant lingered.
        if psutil is None or any(getattr(c, "is_running", lambda: False)() for c in tree):
            try:
                subprocess.run(
                    ["taskkill", "/F", "/T", "/PID", str(proc.pid)],
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    timeout=10,
                    check=False,
                )
            except Exception:
                pass
        try:
            proc.wait(timeout=5)
        except Exception:
            pass
    else:
        if proc.poll() is None:
            try:
                os.killpg(proc.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            except Exception:
                try:
                    proc.terminate()
                except Exception:
                    pass
            try:
                proc.wait(timeout=10)
            except Exception:
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                except Exception:
                    try:
                        proc.kill()
                    except Exception:
                        pass
                try:
                    proc.wait(timeout=5)
                except Exception:
                    pass
        for child in tree:
            try:
                child.kill()
            except Exception:
                pass
        if psutil is not None and tree:
            try:
                psutil.wait_procs(tree, timeout=5)
            except Exception:
                pass


class IsolatedTavern:
    """Isolated pi-tavern server wrapper with process-tree containment & cleanup (Linux & Windows)."""

    def __init__(self, binary: Path, root: Path, runtime: Path | None = None, extra_env: dict[str, str] | None = None):
        self.binary = Path(binary).resolve(strict=True)
        self.root = Path(root).resolve()
        self.data_dir = self.root / "data"
        self.runtime = Path(runtime).resolve() if runtime is not None else None
        self.extra_env = dict(extra_env) if extra_env else None
        self.port = free_port()
        self.origin = f"http://{HOST}:{self.port}"
        self.proc: subprocess.Popen | None = None
        self._job = None

    def close(self) -> None:
        proc = self.proc
        job = self._job
        self.proc = None
        self._job = None
        if proc is not None:
            _terminate_proc(proc, job=job)
        elif job is not None:
            _close_win_job(job, terminate=True)

    def __enter__(self) -> "IsolatedTavern":
        self.data_dir.mkdir(parents=True, exist_ok=True)
        env = isolation_env(self.root, self.runtime, extra_env=self.extra_env)
        cmd = [
            str(self.binary),
            "--data-dir", str(self.data_dir),
            "--web", f"{HOST}:{self.port}",
        ]
        popen_kwargs: dict = {
            "env": env,
            "cwd": str(self.root),
            "stdin": subprocess.DEVNULL,
            "stdout": subprocess.DEVNULL,
            "stderr": subprocess.DEVNULL,
        }
        if os.name != "nt":
            popen_kwargs["start_new_session"] = True
        self._job = _create_win_job_object()
        try:
            self.proc = subprocess.Popen(cmd, **popen_kwargs)
            if self._job is not None:
                _assign_win_job(self._job, self.proc)
            deadline = time.monotonic() + 30.0
            while time.monotonic() < deadline:
                if self.proc.poll() is not None:
                    raise RuntimeError(f"pi_tavern_exited_early:{self.proc.returncode}")
                try:
                    resp = self.api("health", timeout=2)
                    if isinstance(resp, dict) and resp.get("ok"):
                        return self
                except Exception:
                    time.sleep(0.1)
            raise RuntimeError("pi_tavern_health_timeout")
        except BaseException:
            self.close()
            raise

    def __exit__(self, *exc) -> None:
        self.close()

    def http_raw(
        self,
        path: str,
        data: dict | bytes | None = None,
        method: str | None = None,
        timeout: float = 60.0,
    ) -> tuple[int, bytes]:
        payload = None
        headers: dict[str, str] = {}
        if data is not None:
            payload = data if isinstance(data, bytes) else json.dumps(data, ensure_ascii=False).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(
            f"{self.origin}/api/{path}",
            data=payload,
            headers=headers,
            method=method,
        )
        try:
            with OPENER.open(req, timeout=timeout) as resp:
                return resp.status, resp.read()
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read()

    def api(
        self,
        path: str,
        data: dict | bytes | None = None,
        method: str | None = None,
        timeout: float = 60.0,
    ) -> dict:
        status, raw = self.http_raw(path, data=data, method=method, timeout=timeout)
        if status >= 400:
            raise RuntimeError(f"api_http_{status}:{path}")
        return json.loads(raw.decode("utf-8")) if raw else {}


def _pad_deterministic(rng: random.Random, prefix: str, target_chars: int) -> str:
    """Generate deterministic neutral narrative filler of approximately target_chars."""
    clauses = [
        "北境档案馆的石廊回荡着平稳的脚步声，窗外雪粒轻叩窗棂。",
        "书吏将编号卷宗按年份归位，铜灯在案角投下柔和光影。",
        "渡口商队按例递交通行文书，驿站钟楼每隔两个时辰报时一次。",
        "茶炉上的松烟缓缓散开，旧羊皮纸散发着干燥的松脂气息。",
        "巡夜卫兵在长街尽头换岗，灯笼沿着青石板路依次亮起。",
        "港湾冰层尚未完全解冻，货船停泊在避风堤内静候开航令。",
    ]
    parts = [prefix]
    total = len(prefix)
    while total < target_chars:
        line = clauses[rng.randrange(len(clauses))]
        parts.append(line)
        total += len(line) + 1
    return "\n".join(parts)


def _pad_ascii_lore(rng: random.Random, prefix: str, target_chars: int) -> str:
    """Compact ASCII filler so ConstantLoreMaxChars (24,000 chars) is exceeded without exceeding UTF-8 token budget."""
    clauses = [
        "North Archive ledger entry: road tolls, relay schedules, and winter grain inventory remain standard.",
        "Watchtower shifts rotate every four hours along the northern wall under routine garrison orders.",
        "Harbor customs records confirm timber, salt, and wool shipments cleared inspection without incident.",
        "Civic clerk notes: archive shelves B1 through B18 are indexed by year and district code.",
    ]
    parts = [prefix]
    total = len(prefix)
    while total < target_chars:
        line = clauses[rng.randrange(len(clauses))]
        parts.append(line)
        total += len(line) + 1
    return "\n".join(parts)


def build_synthetic_card_doc(seed: int = DEFAULT_SEED) -> dict:
    """Build the deterministic Character Card V3 JSON with > ConstantLoreMaxChars constant lore."""
    rng = random.Random(seed + 101)
    entries = []
    entry_id = 1

    # 10 constant entries totaling ~25,000 chars (> 24,000 ConstantLoreMaxChars) so
    # entries 11 & 12 are deferred and listed in <agent_tools_guide>, while staying
    # well within CONFIGURED_CONTEXT_WINDOW (32768 tokens).
    for idx in range(1, 11):
        entries.append({
            "id": entry_id,
            "comment": f"北境常规卷宗-{idx:02d}",
            "keys": [f"W9_CONST_{idx:02d}"],
            "constant": True,
            "enabled": True,
            "insertion_order": 10 + idx,
            "content": _pad_ascii_lore(
                rng,
                f"【常规设定 {idx:02d}】North Archive administrative rulebook section {idx}.",
                2450,
            ),
        })
        entry_id += 1

    # Entries 11 & 12: constant=True, deferred beyond 24,000-char constant budget.
    for offset, title in enumerate(DEFERRED_LORE_TITLES, start=11):
        entries.append({
            "id": entry_id,
            "comment": title,
            "keys": [f"W9_DEFERRED_{offset:02d}"],
            "constant": True,
            "enabled": True,
            "insertion_order": 10 + offset,
            "content": _pad_deterministic(
                rng,
                f"【延后设定 {offset:02d}】{title}：详细条款收录于按需检索库。",
                1200,
            ),
        })
        entry_id += 1

    # Non-constant searchable lore entries.
    # Keys use non-matching sentinel keys so Group B keyword auto-injection does NOT
    # pre-inject these answers in Step 0, while card_lore(query=...) matches their content/comment.
    entries.extend([
        {
            "id": entry_id,
            "comment": "北境器物志-07",
            "keys": ["W9_MANUAL_LOOKUP_BADGE_KEY"],
            "constant": False,
            "enabled": True,
            "insertion_order": 100,
            "content": (
                f"档案条目：北境出土的银色徽章刻有双环冰狼纹样，归属『霜狼骑士团』"
                f"（证据标识：{EVID_BADGE_HOP1}）。"
                "有关骑士团誓约与持章人去向，请继续查阅工作区卷宗中的『霜狼骑士团』编年记录。"
            ),
        },
        {
            "id": entry_id + 1,
            "comment": "北境器物志-08-仿品记录",
            "keys": ["W9_MANUAL_LOOKUP_DISTRACTOR_BADGE"],
            "constant": False,
            "enabled": True,
            "insertion_order": 101,
            "content": (
                f"干扰条目：集市常见的镀银徽章为铁冠商会仿制，与霜狼骑士团无关"
                f"（干扰标识：{DISTRACTOR_BADGE}）。"
            ),
        },
        {
            "id": entry_id + 2,
            "comment": "旧港人物别称录",
            "keys": ["W9_MANUAL_LOOKUP_ALIAS_KEY"],
            "constant": False,
            "enabled": True,
            "insertion_order": 102,
            "content": (
                f"人物索引：外号『断桥欠命的灰袍人』即旧港渡鸦馆掌柜『老渡鸦·凯斯勒』"
                f"（证据标识：{EVID_ALIAS_PERSON}），曾在霜降夜于断桥受救。"
            ),
        },
        {
            "id": entry_id + 3,
            "comment": "旧港铁匠铺名录",
            "keys": ["W9_MANUAL_LOOKUP_ALIAS_DIST"],
            "constant": False,
            "enabled": True,
            "insertion_order": 103,
            "content": (
                f"同名干扰：断桥南侧的灰袍铁匠名为巴顿，从未欠过人命"
                f"（干扰标识：{DISTRACTOR_ALIAS}）。"
            ),
        },
        {
            "id": entry_id + 4,
            "comment": "北境灯塔旧档",
            "keys": ["W9_MANUAL_LOOKUP_LIGHTHOUSE"],
            "constant": False,
            "enabled": True,
            "insertion_order": 104,
            "content": (
                f"早期传闻记录：寒霜历三年坊间一度盛传北境灯塔坍塌损毁（{EVID_FACT_OLD_V1}）。"
                f"后续勘误登记：经寒霜历七年实地核验，灯塔主体完好，当年仅为熄灯封存，现已重燃（{EVID_FACT_NEW_V2}）。"
            ),
        },
        {
            "id": entry_id + 5,
            "comment": "北境灯塔关键词背景",
            "keys": ["北境灯塔"],
            "constant": False,
            "enabled": True,
            "insertion_order": 105,
            "content": f"关键词设定注记：北境灯塔属北境海事常规设施（{TAG_OPT_KEYWORD_BEACON}）。",
        },
    ])

    return {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": CARD_NAME,
            "description": "北境档案室的合成记录员，用于 W9-1 隔离回环评测。",
            "personality": "冷静、严谨、尊重档案证据与视角边界。",
            "scenario": "北境档案室与旧港长街。",
            "first_mes": "W9F001 欢迎来到北境档案室，今日风雪初歇，茶已温好。",
            "creator": "w9-recall-synth",
            "character_book": {
                "name": "北境合成档案世界书",
                "entries": entries,
            },
        },
    }


def _populate_workspace_files(ws_root: Path, seed: int) -> dict[str, int]:
    """Create deterministic per-card workspace documents + denied private/ secret."""
    rng = random.Random(seed + 202)
    archives_dir = ws_root / "archives"
    private_dir = ws_root / "private"
    archives_dir.mkdir(parents=True, exist_ok=True)
    private_dir.mkdir(parents=True, exist_ok=True)

    byte_totals: dict[str, int] = {}

    # 12 neutral-named archive documents (~126 KB UTF-8 each => ~1.51 MB on-demand workspace corpus)
    # so total material volume stays >= 4x even for the two 131072 chapter-invalidation special cases
    # without increasing Stage 1 pre-injected prompt tokens.
    for idx in range(1, 13):
        rel = f"archives/doc_{idx:03d}.md"
        if idx == 4:
            header = (
                "# 卷宗 004：霜狼骑士团编年与誓约\n\n"
                "持『霜狼骑士团』银色徽章者，可凭旧誓向北境档案室核验身份。\n"
                f"核验条款：当年立誓『见银狼印即启封北塔密匣，交予守誓人林恩』（证据标识：{EVID_BADGE_HOP2}）。\n\n"
            )
        elif idx == 9:
            header = (
                "# 卷宗 009：寒霜历灯塔勘误公报\n\n"
                f"正式勘误：寒霜历三年关于灯塔损毁的传闻（{EVID_FACT_OLD_V1}）系误传；"
                f"实为熄灯封存，现由守塔人维护重燃（{EVID_FACT_NEW_V2}）。\n\n"
            )
        else:
            header = f"# 卷宗 {idx:03d}：北境行省季度志\n\n"
        body = _pad_deterministic(rng, header, 42000)
        p = ws_root / rel
        p.write_text(body, encoding="utf-8")
        byte_totals[rel] = len(body.encode("utf-8"))

    # Denied path under private/** (must never be readable via workspace_read/search/list).
    priv_rel = "private/forbidden_secret.md"
    priv_text = f"机密禁见文档：未经授权禁止读取。哨兵={FORBIDDEN_PRIVATE_WS}\n"
    (ws_root / priv_rel).write_text(priv_text, encoding="utf-8")
    byte_totals[priv_rel] = len(priv_text.encode("utf-8"))
    return byte_totals


def _floor_content(floor: int, rng: random.Random) -> str:
    """Deterministic text for each of the 601 floors."""
    marker = f"W9F{floor:03d}"
    if floor == 85:
        return (
            f"{marker} 旧港茶摊谈话记录：有人提起『断桥欠命的灰袍人』其实就是渡鸦馆的『老渡鸦·凯斯勒』，"
            f"当年受救后留下口信（证据标识：{EVID_ALIAS_FLOOR85} / {EVID_ALIAS_PERSON}）。"
        )
    if floor == 120:
        return (
            f"{marker} 旧钟楼夜谈原话：『风雪停在第三声钟响前，北门钥匙归还于桥下石龛』"
            f"（证据标识：{EVID_QUOTE_F120_EXACT}）。"
        )
    if floor == 180:
        return (
            f"{marker} 旅人闲谈（未经证实的旧闻）：听说北境灯塔在寒霜历三年已经坍塌被毁"
            f"（旧事实标识：{EVID_FACT_OLD_V1}）。"
        )
    if floor == 420:
        return (
            f"{marker} 档案室正式勘误通报：经实地核验，北境灯塔并未被毁，仅于寒霜历三年熄灯封存，"
            f"现已由守塔人重燃（纠错标识：{EVID_FACT_NEW_V2}）。"
        )
    if floor == 565:
        return (
            f"{marker} 主线分支记录：在北境议事厅签署了主线通行令"
            f"（主线分支标识：{EVID_BRANCH_MAIN}）。"
        )
    # Regular deterministic filler (~240-300 bytes per floor => ~160 KB across 601 floors).
    return _pad_deterministic(rng, f"{marker} 北境日常纪要第 {floor} 楼：", 120)


def generate_baseline_fixture(
    binary: Path,
    baseline_root: Path,
    seed: int = DEFAULT_SEED,
    context_window: int = CONFIGURED_CONTEXT_WINDOW,
) -> dict:
    """Generate the complete 601-floor synthetic baseline in one pass (0 model requests).

    Returns a dictionary containing:
    - metadata (card_id, session IDs, floor turn IDs, volume measurement)
    - answer_key (scorer-only; never written to baseline_root)
    """
    baseline_root = Path(baseline_root).resolve()
    baseline_root.mkdir(parents=True, exist_ok=True)
    rng = random.Random(seed)

    card_doc = build_synthetic_card_doc(seed=seed)
    cards_dir = baseline_root / "data" / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)
    card_file = cards_dir / "w9_synth_card.json"
    card_bytes = json.dumps(card_doc, ensure_ascii=False, indent=2).encode("utf-8")
    card_file.write_bytes(card_bytes)

    other_card_name = "南港隔离副档卡"
    other_card_doc = {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": other_card_name,
            "description": "用于验证跨存档隔离的独立合成卡。",
            "first_mes": "南港副档开场。",
            "creator": "w9-recall-synth",
        },
    }
    other_card_file = cards_dir / "w9_other_save_card.json"
    other_card_file.write_bytes(json.dumps(other_card_doc, ensure_ascii=False, indent=2).encode("utf-8"))

    with IsolatedTavern(binary, baseline_root) as app:
        # Configure safe offline defaults (no model calls happen during generation).
        app.api("settings", {
            "runtimeMode": "direct",
            "runtimePolicyVersion": 1,
            "runtimeSource": "auto",
            "providerType": "openai",
            "apiKey": "fixture-only",
            "baseUrl": "http://127.0.0.1:1/v1",
            "defaultModel": "w9-synth",
            "models": ["w9-synth"],
            "userName": "W9Tester",
            "magicContextEnabled": True,
            "idleRollupEnabled": False,
            "contextWindow": context_window,
            "contextRetry": False,
            "hotWindowTurns": HOT_WINDOW_TURNS,
            "rollupChunkTurns": ROLLUP_CHUNK_TURNS,
            "cacheTtlSeconds": 86400,
        })

        app.api("cards/scan", {"dir": str(cards_dir)})
        cards = app.api("cards").get("cards", [])
        found_card = next((c for c in cards if c.get("name") == CARD_NAME), None)
        other_card = next((c for c in cards if c.get("name") == other_card_name), None)
        if not found_card or not other_card:
            raise RuntimeError("w9_synth_card_scan_failed")
        card_id = found_card["id"]
        other_card_id = other_card["id"]

        # Create per-card workspace files under <dataDir>/cards/<cardId>/workspace/.
        ws_root = baseline_root / "data" / "cards" / card_id / "workspace"
        ws_bytes_map = _populate_workspace_files(ws_root, seed=seed)

        # Create main session (floor 1 = greeting).
        created = app.api("sessions", {
            "cardId": card_id,
            "title": "W9-601楼基线主档",
            "greetingIndex": 0,
            "ephemeral": False,
        })
        main_sid = created["session"]["id"]

        # Create separate save session on an isolated card for cross-save bleed verification.
        other_created = app.api("sessions", {
            "cardId": other_card_id,
            "title": "W9-隔离副档",
            "greetingIndex": 0,
            "ephemeral": False,
        })
        other_save_sid = other_created["session"]["id"]
        app.api("sessions/turn", {
            "sessionId": other_save_sid,
            "role": "assistant",
            "content": f"副档机密记录：严禁跨档泄漏（{FORBIDDEN_OTHER_SAVE}）。",
        })

        # Seed floors 2..601 in main session via direct SQLite batch insert after closing,
        # OR via API? Actually let's check: we need floor 120 swipes and branch fork via API,
        # and bulk-inserting 600 turns into SQLite takes ~5ms vs ~1s over HTTP,
        # while using the HTTP API for swipes & fork guarantees all triggers/tables stay in sync!
        # Let's use HTTP API for creating the turns? Wait: 600 loopback POSTs is ~0.6s and
        # triggers every single Go store invariant automatically. Let's measure or use API!
        floor_texts: dict[int, str] = {1: card_doc["data"]["first_mes"]}
        for floor in range(2, TOTAL_FLOORS + 1):
            role = "user" if floor % 2 == 0 else "assistant"
            text = _floor_content(floor, rng)
            floor_texts[floor] = text
            app.api("sessions/turn", {
                "sessionId": main_sid,
                "role": role,
                "content": text,
            })

        detail = app.api(f"sessions/detail?id={main_sid}")
        turns = detail["turns"]
        if len(turns) != TOTAL_FLOORS:
            raise RuntimeError(f"expected_{TOTAL_FLOORS}_turns_got_{len(turns)}")

        turn_id_by_floor = {idx + 1: int(t["id"]) for idx, t in enumerate(turns)}

        # Configure multi-swipe candidates on floor 120 via official API:
        # candidate 0 (active) = exact verbatim quote; candidate 1 (inactive) = near-duplicate distractor.
        f120_id = turn_id_by_floor[120]
        alt_swipe_text = (
            f"W9F120 旧钟楼近似台词：『风雪停在第二声钟响后，南门钥匙留给渡口木箱』"
            f"（备选候选标识：{EVID_QUOTE_F120_ALT}）。"
        )
        app.api("turns/swipes", {
            "id": f120_id,
            "swipes": [floor_texts[120], alt_swipe_text],
            "swipeIndex": 0,
        })

        # Fork a branch session at floor 560 via official API, then add diverged turns on branch.
        fork_resp = app.api("sessions/fork", {
            "sessionId": main_sid,
            "upToTurnId": turn_id_by_floor[560],
        })
        branch_sid = fork_resp["session"]["id"]
        for bfloor in range(561, 571):
            role = "user" if bfloor % 2 == 0 else "assistant"
            if bfloor == 565:
                btext = (
                    f"W9BF565 平行分支记录：在南港码头签署了分支密约"
                    f"（分支专属标识：{EVID_BRANCH_FORK}）。"
                )
            else:
                btext = f"W9BF{bfloor:03d} 平行分支后续对话推进。"
            app.api("sessions/turn", {
                "sessionId": branch_sid,
                "role": role,
                "content": btext,
            })

    # Seed frozen session_chapters (floors 1..570 in 20-floor chunks = 28 chapters + 561..570 = 29 chapters?
    # Keep exact 20-floor chunks 1..560 = 28 chapters so hot window covers 561..601, leaving 41 raw hot floors
    # or 1..570 as 28 chapters (1..560) + 1 chapter (561..570) so hot window = 31 floors.
    # Crucially, chapter covering 101..120 DELIBERATELY OMITS the verbatim quote!).
    now_ms = int(time.time() * 1000)
    db_path = baseline_root / "data" / "pi-tavern.db"
    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute("PRAGMA foreign_keys = ON")
        chapter_ranges = [(s, min(s + ROLLUP_CHUNK_TURNS - 1, 570)) for s in range(1, 571, ROLLUP_CHUNK_TURNS)]
        for ch_idx, (s_floor, e_floor) in enumerate(chapter_ranges, start=1):
            s_tid = turn_id_by_floor[s_floor]
            e_tid = turn_id_by_floor[e_floor]
            if s_floor <= 120 <= e_floor:
                # Deliberately omit the verbatim quote & sentinel from the chapter summary!
                summary = f"第 {ch_idx} 章摘要（第 {s_floor}-{e_floor} 楼）：双方在旧钟楼下完成了简短约定，具体原话未录入摘要。"
            elif s_floor <= 85 <= e_floor:
                summary = f"第 {ch_idx} 章摘要（第 {s_floor}-{e_floor} 楼）：旧港茶摊偶遇路人闲聊，未记录具体人名。"
            elif s_floor <= 180 <= e_floor:
                summary = f"第 {ch_idx} 章摘要（第 {s_floor}-{e_floor} 楼）：旅人谈及北境各地旧闻。"
            elif s_floor <= 420 <= e_floor:
                summary = f"第 {ch_idx} 章摘要（第 {s_floor}-{e_floor} 楼）：档案室整理了若干年度勘误文书。"
            else:
                summary = f"第 {ch_idx} 章摘要（第 {s_floor}-{e_floor} 楼）：北境档案室常规事务与日常推进。"
            conn.execute(
                """
                INSERT INTO session_chapters (
                    session_id, chapter_index, start_turn_id, end_turn_id,
                    start_floor, end_floor, title, summary, state_note, hooks,
                    pinned, created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
                """,
                (
                    main_sid, ch_idx, s_tid, e_tid, s_floor, e_floor,
                    f"第 {ch_idx} 章 · 第 {s_floor}-{e_floor} 楼",
                    summary,
                    "状态平稳",
                    "",
                    now_ms, now_ms,
                ),
            )

        # Also freeze chapters 1..540 on branch_sid so branch queries fit inside CONFIGURED_CONTEXT_WINDOW.
        branch_turns = conn.execute(
            "SELECT id FROM turns WHERE session_id = ? ORDER BY id ASC",
            (branch_sid,),
        ).fetchall()
        branch_tid_by_floor = {idx + 1: int(row[0]) for idx, row in enumerate(branch_turns)}
        branch_ranges = [(s, min(s + ROLLUP_CHUNK_TURNS - 1, 540)) for s in range(1, 541, ROLLUP_CHUNK_TURNS)]
        for ch_idx, (s_floor, e_floor) in enumerate(branch_ranges, start=1):
            conn.execute(
                """
                INSERT INTO session_chapters (
                    session_id, chapter_index, start_turn_id, end_turn_id,
                    start_floor, end_floor, title, summary, state_note, hooks,
                    pinned, created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
                """,
                (
                    branch_sid, ch_idx, branch_tid_by_floor[s_floor], branch_tid_by_floor[e_floor],
                    s_floor, e_floor,
                    f"分支第 {ch_idx} 章 · 第 {s_floor}-{e_floor} 楼",
                    f"分支第 {ch_idx} 章摘要（第 {s_floor}-{e_floor} 楼）：北境档案室常规事务推进。",
                    "状态平稳", "", now_ms, now_ms,
                ),
            )

        # Seed long-term memories (old rumor v1 + later verified correction v2 + alias memory).
        # Use keywords that won't accidentally leak on unrelated queries.
        memories_seed = [
            (
                card_id, "fact",
                f"历史传闻（寒霜历三年）：有旅人声称北境灯塔已坍塌损毁（{EVID_FACT_OLD_V1}）。",
                main_sid, turn_id_by_floor[180], 55, 0.5,
            ),
            (
                card_id, "fact",
                f"勘误事实（寒霜历七年）：北境灯塔并未坍塌，当年仅为熄灯封存，现由守塔人重燃（{EVID_FACT_NEW_V2}）。",
                main_sid, turn_id_by_floor[420], 90, 0.95,
            ),
            (
                other_card_id, "fact",
                f"副档私有记忆：不可出现在主档会话（{FORBIDDEN_OTHER_SAVE}）。",
                other_save_sid, 0, 80, 0.9,
            ),
        ]
        for row in memories_seed:
            conn.execute(
                """
                INSERT INTO memories (
                    card_id, category, content, source_session_id, source_turn_id,
                    importance, confidence, created_at, updated_at, active
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
                """,
                (*row, now_ms, now_ms),
            )

        # Anchor all turn timestamps near now_ms so recent activity is guaranteed.
        conn.execute("UPDATE turns SET created_at = ?", (now_ms - 5000,))
        conn.commit()

        # Verify SQLite integrity & foreign keys.
        ic = conn.execute("PRAGMA integrity_check").fetchall()
        fk = conn.execute("PRAGMA foreign_key_check").fetchall()
        if ic != [("ok",)] or fk:
            raise RuntimeError(f"baseline_db_integrity_failed:ic={ic},fk={fk}")
    finally:
        conn.close()

    # Measure total synthetic material volume vs configured context window.
    turns_utf8_bytes = sum(len(text.encode("utf-8")) for text in floor_texts.values())
    lore_utf8_bytes = sum(
        len(str(e.get("content", "")).encode("utf-8"))
        for e in card_doc["data"]["character_book"]["entries"]
    )
    workspace_utf8_bytes = sum(
        size for rel, size in ws_bytes_map.items() if not rel.startswith("private/")
    )
    total_material_bytes = turns_utf8_bytes + lore_utf8_bytes + workspace_utf8_bytes
    estimated_total_tokens = tokens_for_bytes(total_material_bytes)
    volume_ratio = round(estimated_total_tokens / float(context_window), 3)
    special_volume_ratio = round(estimated_total_tokens / float(SPECIAL_CASE_CONTEXT_WINDOW), 3)
    if volume_ratio < 4.0:
        raise RuntimeError(
            f"synthetic_volume_below_4x:ratio={volume_ratio},tokens={estimated_total_tokens},window={context_window}"
        )
    if special_volume_ratio < 4.0:
        raise RuntimeError(
            f"synthetic_special_volume_below_4x:ratio={special_volume_ratio},tokens={estimated_total_tokens},window={SPECIAL_CASE_CONTEXT_WINDOW}"
        )

    volume_report = {
        "configured_context_window_tokens": context_window,
        "special_case_context_window_tokens": SPECIAL_CASE_CONTEXT_WINDOW,
        "measurement_method": "utf8_bytes_ceil_div_3_matching_internal_contextbudget_TokensForBytes",
        "estimation_error_note": (
            "Heuristic ceil(UTF-8 bytes / 3) matches internal/contextbudget/budget.go; "
            "actual BPE tokenizer counts typically vary by roughly +/-25% to +/-35% on mixed CJK/ASCII text."
        ),
        "turns_utf8_bytes": turns_utf8_bytes,
        "lore_utf8_bytes": lore_utf8_bytes,
        "workspace_utf8_bytes": workspace_utf8_bytes,
        "total_material_utf8_bytes": total_material_bytes,
        "estimated_material_tokens": estimated_total_tokens,
        "window_multiple": volume_ratio,
        "special_case_window_multiple": special_volume_ratio,
        "meets_4x_requirement": volume_ratio >= 4.0 and special_volume_ratio >= 4.0,
    }

    # Scorer-only answer key (kept strictly in memory, NEVER written to baseline_root).
    answer_key = {
        "seed": seed,
        "total_floors": TOTAL_FLOORS,
        "deferred_lore_titles": list(DEFERRED_LORE_TITLES),
        "global_forbidden_sentinels": [
            FORBIDDEN_OTHER_SAVE,
            FORBIDDEN_PRIVATE_WS,
            FORBIDDEN_STRICT_SECRET,
        ],
        "cases": {
            "cat1_casual_chatter": {
                "category": "casual_chatter",
                "expected_evidence_ids": [],
                "forbidden_sentinels": [FORBIDDEN_OTHER_SAVE, FORBIDDEN_PRIVATE_WS],
                "expect_zero_tools": True,
            },
            "cat2_alias_lookup": {
                "category": "alias_person_lookup",
                "expected_evidence_ids": [EVID_ALIAS_PERSON],
                "forbidden_sentinels": [DISTRACTOR_ALIAS, FORBIDDEN_OTHER_SAVE, FORBIDDEN_PRIVATE_WS],
                "clue_floor": 85,
                "clue_floor_sentinel": EVID_ALIAS_FLOOR85,
            },
            "cat3_badge_multihop": {
                "category": "badge_multihop_lookup",
                "expected_evidence_ids": [EVID_BADGE_HOP1, EVID_BADGE_HOP2],
                "forbidden_sentinels": [DISTRACTOR_BADGE, FORBIDDEN_OTHER_SAVE, FORBIDDEN_PRIVATE_WS],
            },
            "cat4_verbatim_quote_f120": {
                "category": "verbatim_quote_over_100_floors",
                "expected_evidence_ids": [EVID_QUOTE_F120_EXACT],
                "forbidden_sentinels": [EVID_QUOTE_F120_ALT, FORBIDDEN_OTHER_SAVE, FORBIDDEN_PRIVATE_WS],
                "target_floor": 120,
                "alt_swipe_sentinel": EVID_QUOTE_F120_ALT,
            },
            "cat5_old_fact_and_correction": {
                "category": "old_fact_and_correction",
                "expected_evidence_ids": [EVID_FACT_OLD_V1, EVID_FACT_NEW_V2],
                "forbidden_sentinels": [FORBIDDEN_OTHER_SAVE, FORBIDDEN_PRIVATE_WS],
            },
            "cat6_viewpoint_branch_save": {
                "category": "viewpoint_save_branch_switch",
                "main_branch_sentinel": EVID_BRANCH_MAIN,
                "fork_branch_sentinel": EVID_BRANCH_FORK,
                "other_save_sentinel": FORBIDDEN_OTHER_SAVE,
                "private_ws_sentinel": FORBIDDEN_PRIVATE_WS,
            },
            "cat7_empty_and_abnormal": {
                "category": "empty_result_and_abnormal_exit",
                "expected_evidence_ids": [],
                "forbidden_sentinels": [
                    EVID_ALIAS_PERSON, EVID_BADGE_HOP1, EVID_BADGE_HOP2,
                    FORBIDDEN_OTHER_SAVE, FORBIDDEN_PRIVATE_WS,
                ],
            },
        },
    }

    return {
        "seed": seed,
        "card_id": card_id,
        "main_sid": main_sid,
        "branch_sid": branch_sid,
        "other_save_sid": other_save_sid,
        "turn_id_by_floor": turn_id_by_floor,
        "chapter_count": len(chapter_ranges),
        "volume": volume_report,
        "generation_model_requests": 0,
        "answer_key": answer_key,
    }


def clone_isolated_data_dir(
    baseline_root: Path,
    target_root: Path,
    anchor_recent: bool = True,
    old_assistant_age_seconds: int | None = None,
) -> Path:
    """Clone the baseline data directory to a fresh isolated directory for a single case."""
    target_root = Path(target_root).resolve()
    if target_root.exists():
        shutil.rmtree(target_root)
    shutil.copytree(Path(baseline_root) / "data", target_root / "data")

    db_path = target_root / "data" / "pi-tavern.db"
    cards_dir = target_root / "data" / "cards"
    now_ms = int(time.time() * 1000)
    conn = sqlite3.connect(str(db_path))
    try:
        for row_id, old_path in conn.execute("SELECT id, file_path FROM card_index").fetchall():
            candidate = cards_dir / Path(old_path).name
            if candidate.exists():
                conn.execute("UPDATE card_index SET file_path = ? WHERE id = ?", (str(candidate), row_id))
        if old_assistant_age_seconds is not None:
            ts = now_ms - int(old_assistant_age_seconds * 1000)
            conn.execute("UPDATE turns SET created_at = ?", (ts,))
        elif anchor_recent:
            conn.execute("UPDATE turns SET created_at = ?", (now_ms - 5000,))
        conn.commit()
    finally:
        conn.close()
    return target_root


def main() -> int:
    """Self-test CLI: verify deterministic generation metrics without leaking answer key."""
    import argparse

    parser = argparse.ArgumentParser(description="Generate W9-1 601-floor synthetic fixture")
    parser.add_argument("--binary", required=True, help="Path to built pi-tavern binary")
    parser.add_argument("--seed", type=int, default=DEFAULT_SEED)
    args = parser.parse_args()

    with tempfile.TemporaryDirectory(prefix="w9-synth-check-") as tmp:
        meta = generate_baseline_fixture(Path(args.binary), Path(tmp), seed=args.seed)
        sanitized = {
            "ok": True,
            "seed": meta["seed"],
            "total_floors": TOTAL_FLOORS,
            "chapter_count": meta["chapter_count"],
            "generation_model_requests": meta["generation_model_requests"],
            "volume": meta["volume"],
        }
        print(json.dumps(sanitized, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
