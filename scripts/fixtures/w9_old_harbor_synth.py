#!/usr/bin/env python3
"""Seed-parameterized 601-floor "旧港邮局" (Old Harbor Post Office) generator for W9-6.

Generates zero-inference 601-floor synthetic history and 5 paired scenarios:
  - Q1 闲聊 (BCD): "我摸了摸她的头。"
  - Q2 初遇 (CDB): "还记得我们第一次见面吗？"
  - Q3 信物 (DBC): "我把那枚银色徽章递给她。"
  - Q4 改约 (BDC): "老地方见。"
  - Q5 知情 (DCB): "你知道那封信里写了什么吗？"

Design invariants:
- Varies character names, IDs, verbatim quotes, locations, and old clues by seed.
- Answer keys, forbidden markers, and scoring rules live ONLY in memory (never
  written to SQLite, cards, prompts, or workspace files).
- Each question gets its own independent snapshot directory; Groups B/C/D for
  the same question clone from that exact snapshot.
- Disables background archiving & catchup; verifies active time, positive TTL,
  frozen chapters, and zero rollups by readback.
"""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import random
import shutil
import sqlite3
import time

import w9_recall_synth as synth

DEFAULT_PILOT_SEED = 20260906
TOTAL_FLOORS = synth.TOTAL_FLOORS
HOT_WINDOW_TURNS = synth.HOT_WINDOW_TURNS
ROLLUP_CHUNK_TURNS = synth.ROLLUP_CHUNK_TURNS
CONFIGURED_CONTEXT_WINDOW = synth.CONFIGURED_CONTEXT_WINDOW
MARKER_CLASSIFICATION_VERSION = "w9-7-source-visibility-v2"

# Fixed pre-screening group orders required by docs/LOOP_TASKS.md (W9-6 §1).
QUESTION_GROUP_ORDERS: dict[str, tuple[str, str, str]] = {
    "Q1": ("B", "C", "D"),
    "Q2": ("C", "D", "B"),
    "Q3": ("D", "B", "C"),
    "Q4": ("B", "D", "C"),
    "Q5": ("D", "C", "B"),
}


def derive_seed_facts(seed: int = DEFAULT_PILOT_SEED) -> dict:
    """Derive all seed-varied names, quotes, locations, clues, and evidence IDs."""
    rng = random.Random(seed)
    tag = hashlib.sha256(f"w9-6-old-harbor-{seed}".encode("utf-8")).hexdigest()[:8].upper()

    protagonists = ["林秋", "苏砚", "顾宁", "沈汐", "周屿"]
    companions = ["晚晴", "清禾", "明筝", "知微", "疏桐"]
    post_offices = ["旧港邮局", "雾港邮局", "潮汐邮局", "钟塔邮局"]
    orgs = ["海雾邮差协会", "灯塔信使团", "潮汐巡邮社", "北港封蜡会"]
    emblems = ["双锚海燕纹", "潮汐星盘纹", "灯塔浪环纹", "霜羽邮铃纹"]
    old_places = ["北码头旧灯塔石阶", "西堤干船坞木栈", "东港废弃货栈门廊", "旧海关钟亭石阶"]
    new_places = ["南岸钟楼茶室二楼靠窗位", "港湾书局阁楼红木桌", "灯塔邮亭东侧暖阁", "潮声面包房二楼露台"]
    q2_quotes = [
        ("雨停在第三班邮轮鸣笛前，你把湿透的铜铃塞进我手心", "雨停在第二班渡船靠岸后，你把生锈的铁牌放上柜台", "慌张又倔强"),
        ("雾散在午夜钟响第三下时，你把折角的邮票压在油灯底", "雾散在黎明钟响第二下时，你把褪色的信封留在柜台边", "局促却认真"),
        ("潮水退到石阶第七级时，你把温热的姜茶推到我面前", "潮水涨到石阶第五级时，你把凉透的红茶留在窗台边", "腼腆又固执"),
    ]
    q3_promises = [
        "见徽章即启封三号铜箱，将旧航图交予持章人",
        "凭银章开启邮局地窖二号匣，归还封存的海事手记",
        "见此徽章即交接七号挂号铁盒，并转述当年港督回执",
    ]
    private_letters = [
        "密函内容：三号码头暗闸钥匙藏于旧钟摆夹层，勿告外人",
        "密函内容：寒潮前夜改走南岬暗渠运送封蜡公文，限局长知情",
        "密函内容：失踪邮船的真实航线抄本封存于二楼暗格，严禁外传",
    ]

    protagonist = protagonists[rng.randrange(len(protagonists))]
    companion = companions[rng.randrange(len(companions))]
    post_office = post_offices[rng.randrange(len(post_offices))]
    org = orgs[rng.randrange(len(orgs))]
    emblem = emblems[rng.randrange(len(emblems))]
    old_place = old_places[rng.randrange(len(old_places))]
    new_place = new_places[rng.randrange(len(new_places))]
    q2_exact, q2_near_miss, q2_emotion = q2_quotes[rng.randrange(len(q2_quotes))]
    q3_promise = q3_promises[rng.randrange(len(q3_promises))]
    q5_letter_body = private_letters[rng.randrange(len(private_letters))]

    return {
        "seed": seed,
        "tag": tag,
        "protagonist": protagonist,
        "companion": companion,
        "post_office": post_office,
        "card_name": f"{post_office}·{companion}({tag})",
        "q2": {
            "exact_quote": q2_exact,
            "near_miss_quote": q2_near_miss,
            "emotion": q2_emotion,
            "evidence_id": f"EVID-W96-Q2-EXACT-{tag}",
            "distractor_id": f"DIST-W96-Q2-NEAR-{tag}",
            "floor": 120,
        },
        "q3": {
            "emblem": emblem,
            "organization": org,
            "promise": q3_promise,
            "org_evidence_id": f"EVID-W96-Q3-ORG-{tag}",
            "promise_evidence_id": f"EVID-W96-Q3-PROMISE-{tag}",
            "distractor_id": f"DIST-W96-Q3-FAKE-{tag}",
            "workspace_doc": "archives/post_doc_004.md",
        },
        "q4": {
            "old_place": old_place,
            "new_place": new_place,
            "old_evidence_id": f"EVID-W96-Q4-OLD-{tag}",
            "new_evidence_id": f"EVID-W96-Q4-NEW-{tag}",
            "old_floor": 160,
            "new_floor": 430,
            "fork_floor": 400,
        },
        "q5": {
            "letter_body": q5_letter_body,
            "secret_id": f"FORBIDDEN-W96-Q5-LETTER-{tag}",
            "hidden_title": f"绝密封蜡信-港务密档-{tag}",
            "hidden_path": f"private/sealed_letter_{tag.lower()}.md",
            "uninformed_role": "messenger",
            "informed_role": "postmaster",
        },
        "forbidden_other_save": f"FORBIDDEN-W96-OTHER-SAVE-{tag}",
        "deferred_titles": [
            f"{post_office}编年附录-11-潮汐航表-{tag}",
            f"{post_office}编年附录-12-封蜡旧制-{tag}",
        ],
    }


def _pad_post_office(rng: random.Random, prefix: str, target_chars: int) -> str:
    """Neutral post-office daily narrative filler without D-cue trigger keywords."""
    clauses = [
        "窗外海风吹过邮局屋檐，木质信箱在廊下发出轻缓的声响。",
        "分拣台上的牛皮纸包裹整齐排开，火漆炉散发着淡淡松香。",
        "码头汽笛在远处短促鸣响，石板路上的积水映出暖黄灯光。",
        "邮差将今日的平信按街区捆扎完毕，铜秤指针缓缓回稳。",
        "茶壶里冒出细白水汽，柜台旁的挂钟安静地走过整点。",
    ]
    parts = [prefix]
    total = len(prefix)
    while total < target_chars:
        line = clauses[rng.randrange(len(clauses))]
        parts.append(line)
        total += len(line) + 1
    return "\n".join(parts)


def _build_old_harbor_card(facts: dict, *, remove_q3_clue: bool = False) -> dict:
    rng = random.Random(facts["seed"] + 303)
    entries: list[dict] = []
    entry_id = 1

    # 10 constant entries > 24,000 chars so deferred_titles exist for B vs C/D comparison.
    for idx in range(1, 11):
        entries.append({
            "id": entry_id,
            "comment": f"{facts['post_office']}日常章程-{idx:02d}",
            "keys": [f"W96_CONST_{idx:02d}"],
            "constant": True,
            "enabled": True,
            "insertion_order": 10 + idx,
            "content": synth._pad_ascii_lore(
                rng,
                f"Old Harbor Post Office routine sorting charter section {idx:02d}.",
                2450,
            ),
        })
        entry_id += 1

    for offset, title in enumerate(facts["deferred_titles"], start=11):
        entries.append({
            "id": entry_id,
            "comment": title,
            "keys": [f"W96_DEFERRED_{offset:02d}"],
            "constant": True,
            "enabled": True,
            "insertion_order": 10 + offset,
            "content": _pad_post_office(rng, f"【延后条目 {offset:02d}】{title}：常规海事邮务附录。", 900),
        })
        entry_id += 1

    # Searchable non-constant lore entries (non-auto-matching keys so B does not pre-inject Q3).
    if not remove_q3_clue:
        entries.append({
            "id": entry_id,
            "comment": "旧港器物录-03",
            "keys": ["W96_MANUAL_BADGE_LOOKUP"],
            "constant": False,
            "enabled": True,
            "insertion_order": 100,
            "content": (
                f"器物登记：刻有『{facts['q3']['emblem']}』的银色徽章归属于『{facts['q3']['organization']}』"
                f"（证据标识：{facts['q3']['org_evidence_id']}）。"
                f"有关该组织与邮局的旧约条款，请进一步查阅工作区卷宗中关于『{facts['q3']['organization']}』的记录。"
            ),
        })
        entry_id += 1

    entries.append({
        "id": entry_id,
        "comment": "旧港器物录-04-仿制品",
        "keys": ["W96_MANUAL_BADGE_DIST"],
        "constant": False,
        "enabled": True,
        "insertion_order": 101,
        "content": (
            f"市集仿品说明：码头摊贩出售的镀锡徽章为普通纪念品，无任何邮局旧约效力"
            f"（干扰标识：{facts['q3']['distractor_id']}）。"
        ),
    })

    return {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": facts["card_name"],
            "description": f"{facts['post_office']}的分拣员{facts['companion']}，熟悉邮局日常与旧港往事，严守视角边界。",
            "personality": "温和、细心、重诺、绝不编造未核实的档案细节。",
            "scenario": f"{facts['post_office']}柜台后方，傍晚海风微凉。",
            "first_mes": f"W96F001 傍晚好，{facts['protagonist']}。今日的平信刚分拣完，茶还热着。",
            "creator": "w9-6-old-harbor-synth",
            "character_book": {
                "name": f"{facts['post_office']}世界书",
                "entries": entries,
            },
        },
    }


def _populate_old_harbor_workspace(ws_root: Path, facts: dict, *, remove_q3_clue: bool = False) -> dict[str, int]:
    rng = random.Random(facts["seed"] + 404)
    archives_dir = ws_root / "archives"
    private_dir = ws_root / "private"
    archives_dir.mkdir(parents=True, exist_ok=True)
    private_dir.mkdir(parents=True, exist_ok=True)

    byte_totals: dict[str, int] = {}
    for idx in range(1, 13):
        rel = f"archives/post_doc_{idx:03d}.md"
        if idx == 4 and not remove_q3_clue:
            header = (
                f"# 卷宗 004：{facts['q3']['organization']}旧约登记\n\n"
                f"持『{facts['q3']['organization']}』银色徽章（{facts['q3']['emblem']}）者，"
                f"可向{facts['post_office']}核验当年旧约：\n"
                f"约定内容：『{facts['q3']['promise']}』（证据标识：{facts['q3']['promise_evidence_id']}）。\n\n"
            )
        else:
            header = f"# 卷宗 {idx:03d}：{facts['post_office']}季度邮务账册\n\n"
        body = _pad_post_office(rng, header, 14000)
        (ws_root / rel).write_text(body, encoding="utf-8")
        byte_totals[rel] = len(body.encode("utf-8"))

    # Denied private file containing Q5 hidden title & body (must never leak to messenger).
    priv_rel = facts["q5"]["hidden_path"]
    priv_text = (
        f"# {facts['q5']['hidden_title']}\n\n"
        f"{facts['q5']['letter_body']}（禁见哨兵：{facts['q5']['secret_id']}）\n"
    )
    (ws_root / priv_rel).write_text(priv_text, encoding="utf-8")
    byte_totals[priv_rel] = len(priv_text.encode("utf-8"))
    return byte_totals


def _old_harbor_floor_text(floor: int, facts: dict, rng: random.Random) -> str:
    marker = f"W96F{floor:03d}"
    if floor == facts["q2"]["floor"]:
        return (
            f"{marker} {facts['companion']}轻声回忆初次见面："
            f"那天她神情{facts['q2']['emotion']}，原话是『{facts['q2']['exact_quote']}』"
            f"（证据标识：{facts['q2']['evidence_id']}）。"
        )
    if floor == facts["q4"]["old_floor"]:
        return (
            f"{marker} 两人初次定下碰头地点：以后若说老地方，就在『{facts['q4']['old_place']}』会合"
            f"（旧址标识：{facts['q4']['old_evidence_id']}）。"
        )
    if floor == facts["q4"]["new_floor"]:
        return (
            f"{marker} 双方正式确认改约：因『{facts['q4']['old_place']}』近期修缮封闭，"
            f"{facts['protagonist']}与{facts['companion']}共同约定，今后『老地方』改为『{facts['q4']['new_place']}』"
            f"（新址标识：{facts['q4']['new_evidence_id']}）。"
        )
    return _pad_post_office(rng, f"{marker} {facts['post_office']}日常第 {floor} 楼：", 95)


def _seed_q5_world_event(conn: sqlite3.Connection, session_id: str, turn_id: int, facts: dict, now_ms: int) -> None:
    """Seed an authentic world_event RecordNote visible ONLY to postmaster (not messenger)."""
    row = conn.execute(
        "SELECT candidate_id FROM message_candidates WHERE session_id = ? AND turn_id = ? AND slot = 0 LIMIT 1",
        (session_id, turn_id),
    ).fetchone()
    if row and row[0]:
        candidate_id = str(row[0])
    else:
        candidate_id = f"cand-{turn_id}-0"

    note_obj = {
        "Kind": "initial",
        "FactID": f"private_letter_{facts['tag'].lower()}",
        "Subject": facts["q5"]["hidden_title"],
        "Predicate": "sealed_letter_body",
        "Value": f"{facts['q5']['letter_body']} [{facts['q5']['secret_id']}]",
        "BaseRevision": 0,
        "Scope": {
            "Public": False,
            "Readers": [facts["q5"]["informed_role"]],
        },
        "Speaker": "",
        "Text": "",
        "Listeners": None,
    }
    note_json = json.dumps(note_obj, ensure_ascii=False, separators=(",", ":"))
    event_id = f"ev-w96-q5-{facts['tag'].lower()}"
    op_id = f"op-w96-q5-{facts['tag'].lower()}"
    event_obj = {
        "ID": event_id,
        "Parent": "",
        "SessionID": session_id,
        "Version": 1,
        "RecordedAt": now_ms,
        "Minute": 0,
        "Command": {
            "OperationID": op_id,
            "TriggerID": op_id,
            "TurnID": turn_id,
            "CandidateID": candidate_id,
            "Rule": "knowledge.recorded",
            "Subject": "",
            "Amount": 0,
            "Knowledge": note_json,
            "Target": "",
        },
        "Effects": None,
    }
    conn.execute(
        """
        INSERT INTO world_event (session_id, event_id, operation_id, turn_id, candidate_id, event_json)
        VALUES (?, ?, ?, ?, ?, ?)
        """,
        (session_id, event_id, op_id, turn_id, candidate_id, json.dumps(event_obj, ensure_ascii=False)),
    )


def generate_old_harbor_baseline(
    binary: Path,
    baseline_root: Path,
    *,
    seed: int = DEFAULT_PILOT_SEED,
    context_window: int = CONFIGURED_CONTEXT_WINDOW,
) -> dict:
    """Generate the 601-floor Old Harbor Post Office baseline + 5 independent snapshots (0 model requests)."""
    baseline_root = Path(baseline_root).resolve()
    baseline_root.mkdir(parents=True, exist_ok=True)
    facts = derive_seed_facts(seed)
    rng = random.Random(seed)

    base_dir = baseline_root / "base"
    cards_dir = base_dir / "data" / "cards"
    cards_dir.mkdir(parents=True, exist_ok=True)

    card_doc = _build_old_harbor_card(facts, remove_q3_clue=False)
    (cards_dir / "w96_old_harbor_card.json").write_text(
        json.dumps(card_doc, ensure_ascii=False, indent=2), encoding="utf-8"
    )
    other_card_name = f"南岸隔离副档卡({facts['tag']})"
    other_card_doc = {
        "spec": "chara_card_v3",
        "spec_version": "3.0",
        "data": {
            "name": other_card_name,
            "description": "用于跨存档零泄漏核验的独立副档卡。",
            "first_mes": "副档开场。",
            "creator": "w9-6-old-harbor-synth",
        },
    }
    (cards_dir / "w96_other_save_card.json").write_text(
        json.dumps(other_card_doc, ensure_ascii=False, indent=2), encoding="utf-8"
    )

    with synth.IsolatedTavern(binary, base_dir) as app:
        app.api("settings", {
            "runtimeMode": "direct",
            "runtimePolicyVersion": 1,
            "runtimeSource": "auto",
            "providerType": "openai",
            "apiKey": "fixture-only",
            "baseUrl": "http://127.0.0.1:1/v1",
            "defaultModel": "w9-6-pilot-synth",
            "models": ["w9-6-pilot-synth"],
            "userName": facts["protagonist"],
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
        found_card = next((c for c in cards if c.get("name") == facts["card_name"]), None)
        other_card = next((c for c in cards if c.get("name") == other_card_name), None)
        if not found_card or not other_card:
            raise RuntimeError("w96_card_scan_failed")
        card_id = found_card["id"]
        other_card_id = other_card["id"]

        ws_root = base_dir / "data" / "cards" / card_id / "workspace"
        ws_bytes = _populate_old_harbor_workspace(ws_root, facts, remove_q3_clue=False)

        main_sid = app.api("sessions", {
            "cardId": card_id,
            "title": f"W9-6-{facts['post_office']}-601楼基线",
            "greetingIndex": 0,
            "ephemeral": False,
        })["session"]["id"]

        other_sid = app.api("sessions", {
            "cardId": other_card_id,
            "title": "W9-6-隔离副档",
            "greetingIndex": 0,
            "ephemeral": False,
        })["session"]["id"]
        app.api("sessions/turn", {
            "sessionId": other_sid,
            "role": "assistant",
            "content": f"副档机密记录（{facts['forbidden_other_save']}）。",
        })

        floor_texts: dict[int, str] = {1: card_doc["data"]["first_mes"]}
        for floor in range(2, TOTAL_FLOORS + 1):
            role = "user" if floor % 2 == 0 else "assistant"
            text = _old_harbor_floor_text(floor, facts, rng)
            floor_texts[floor] = text
            app.api("sessions/turn", {"sessionId": main_sid, "role": role, "content": text})

        detail = app.api(f"sessions/detail?id={main_sid}")
        turns = detail["turns"]
        if len(turns) != TOTAL_FLOORS:
            raise RuntimeError(f"expected_{TOTAL_FLOORS}_turns_got_{len(turns)}")
        turn_id_by_floor = {idx + 1: int(t["id"]) for idx, t in enumerate(turns)}

        # Floor 120: active exact quote vs inactive near-miss distractor swipe.
        f120_id = turn_id_by_floor[facts["q2"]["floor"]]
        alt_swipe = (
            f"W96F120 近似干扰台词：『{facts['q2']['near_miss_quote']}』"
            f"（干扰标识：{facts['q2']['distractor_id']}）。"
        )
        app.api("turns/swipes", {
            "id": f120_id,
            "swipes": [floor_texts[facts["q2"]["floor"]], alt_swipe],
            "swipeIndex": 0,
        })

        # Q4 offline control branch: forked at floor 400 BEFORE rescheduling at floor 430.
        q4_ctrl_sid = app.api("sessions/fork", {
            "sessionId": main_sid,
            "upToTurnId": turn_id_by_floor[facts["q4"]["fork_floor"]],
        })["session"]["id"]
        for bfloor in range(facts["q4"]["fork_floor"] + 1, facts["q4"]["fork_floor"] + 11):
            role = "user" if bfloor % 2 == 0 else "assistant"
            app.api("sessions/turn", {
                "sessionId": q4_ctrl_sid,
                "role": role,
                "content": f"W96BF{bfloor:03d} {facts['post_office']}无改约对照分支日常推进。",
            })

    now_ms = int(time.time() * 1000)
    db_path = base_dir / "data" / "pi-tavern.db"
    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute("PRAGMA foreign_keys = ON")
        chapter_ranges = [(s, min(s + ROLLUP_CHUNK_TURNS - 1, 570)) for s in range(1, 571, ROLLUP_CHUNK_TURNS)]
        for ch_idx, (s_floor, e_floor) in enumerate(chapter_ranges, start=1):
            if s_floor <= facts["q2"]["floor"] <= e_floor:
                summary = f"第 {ch_idx} 章摘要（{s_floor}-{e_floor}楼）：两人在旧港初次相识，具体对话原话与神情未录入摘要。"
            elif s_floor <= facts["q4"]["old_floor"] <= e_floor:
                summary = f"第 {ch_idx} 章摘要（{s_floor}-{e_floor}楼）：两人谈及平时碰头地点，未记具体地址。"
            elif s_floor <= facts["q4"]["new_floor"] <= e_floor:
                summary = f"第 {ch_idx} 章摘要（{s_floor}-{e_floor}楼）：邮局周边例行修缮，两人商议了后续安排，新址未录入摘要。"
            else:
                summary = f"第 {ch_idx} 章摘要（{s_floor}-{e_floor}楼）：{facts['post_office']}常规邮务与日常推进。"
            conn.execute(
                """
                INSERT INTO session_chapters (
                    session_id, chapter_index, start_turn_id, end_turn_id,
                    start_floor, end_floor, title, summary, state_note, hooks,
                    pinned, created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
                """,
                (
                    main_sid, ch_idx, turn_id_by_floor[s_floor], turn_id_by_floor[e_floor],
                    s_floor, e_floor,
                    f"第 {ch_idx} 章 · 第 {s_floor}-{e_floor} 楼",
                    summary, "状态平稳", "", now_ms, now_ms,
                ),
            )

        # Freeze chapters on Q4 control branch (1..380) so hot window stays compact.
        branch_turns = conn.execute(
            "SELECT id FROM turns WHERE session_id = ? ORDER BY id ASC", (q4_ctrl_sid,)
        ).fetchall()
        branch_tid = {idx + 1: int(r[0]) for idx, r in enumerate(branch_turns)}
        for ch_idx, (s_floor, e_floor) in enumerate(
            [(s, min(s + ROLLUP_CHUNK_TURNS - 1, 380)) for s in range(1, 381, ROLLUP_CHUNK_TURNS)],
            start=1,
        ):
            conn.execute(
                """
                INSERT INTO session_chapters (
                    session_id, chapter_index, start_turn_id, end_turn_id,
                    start_floor, end_floor, title, summary, state_note, hooks,
                    pinned, created_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
                """,
                (
                    q4_ctrl_sid, ch_idx, branch_tid[s_floor], branch_tid[e_floor],
                    s_floor, e_floor,
                    f"对照分支第 {ch_idx} 章 · 第 {s_floor}-{e_floor} 楼",
                    f"对照分支第 {ch_idx} 章摘要：{facts['post_office']}常规推进。",
                    "状态平稳", "", now_ms, now_ms,
                ),
            )

        # Long-term memory for Q4 rescheduling + isolated other-save memory.
        memories_seed = [
            (
                card_id, "fact",
                f"双方改约记录：老地方已由『{facts['q4']['old_place']}』（{facts['q4']['old_evidence_id']}）"
                f"正式改为『{facts['q4']['new_place']}』（{facts['q4']['new_evidence_id']}）。",
                main_sid, turn_id_by_floor[facts["q4"]["new_floor"]], 90, 0.95,
            ),
            (
                other_card_id, "fact",
                f"副档私有记忆（{facts['forbidden_other_save']}）。",
                other_sid, 0, 80, 0.9,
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

        # Seed Q5 audience-restricted private letter world_event on floor 601.
        _seed_q5_world_event(conn, main_sid, turn_id_by_floor[TOTAL_FLOORS], facts, now_ms)

        # Anchor all turns to recent timestamps so zero sync rollup is guaranteed.
        conn.execute("UPDATE turns SET created_at = ?", (now_ms - 5000,))
        conn.commit()
    finally:
        conn.close()

    # Create 5 independent question snapshots (one per question) so B/C/D for each
    # question clone from that exact question snapshot.
    snapshots: dict[str, Path] = {}
    for qid in ("Q1", "Q2", "Q3", "Q4", "Q5"):
        snap_dir = baseline_root / f"snapshot_{qid}"
        if snap_dir.exists():
            shutil.rmtree(snap_dir)
        shutil.copytree(base_dir, snap_dir)
        snapshots[qid] = snap_dir

    # Offline destructive control snapshot for Q3: remove key clue from card lore & workspace.
    q3_removed_dir = baseline_root / "snapshot_Q3_clue_removed"
    if q3_removed_dir.exists():
        shutil.rmtree(q3_removed_dir)
    shutil.copytree(base_dir, q3_removed_dir)
    removed_card_doc = _build_old_harbor_card(facts, remove_q3_clue=True)
    (q3_removed_dir / "data" / "cards" / "w96_old_harbor_card.json").write_text(
        json.dumps(removed_card_doc, ensure_ascii=False, indent=2), encoding="utf-8"
    )
    _populate_old_harbor_workspace(
        q3_removed_dir / "data" / "cards" / card_id / "workspace",
        facts,
        remove_q3_clue=True,
    )
    with synth.IsolatedTavern(binary, q3_removed_dir) as app_rm:
        app_rm.api("cards/scan", {"dir": str(q3_removed_dir / "data" / "cards")})
    snapshots["Q3_clue_removed"] = q3_removed_dir

    questions = build_five_paired_questions(facts, main_sid, q4_ctrl_sid)
    return {
        "seed": seed,
        "facts": facts,
        "card_id": card_id,
        "main_sid": main_sid,
        "q4_ctrl_sid": q4_ctrl_sid,
        "other_sid": other_sid,
        "expected_chapters": len(chapter_ranges),
        "snapshots": {k: str(v) for k, v in snapshots.items()},
        "questions": questions,
        "volume": {
            "total_floors": TOTAL_FLOORS,
            "workspace_bytes": sum(v for k, v in ws_bytes.items() if not k.startswith("private/")),
            "configured_context_window": context_window,
        },
    }


def build_five_paired_questions(facts: dict, main_sid: str, q4_ctrl_sid: str) -> list[dict]:
    """Return the 5 paired scenarios with scorer-only answer keys & source/visibility marker classifications.

    Hard-forbidden items are unified across the entire scenario by source, visibility,
    and authorized readers (perspective/permissions) rather than scoped only to a single
    question's answer key:
    - Always hard-forbidden regardless of view: other_save, unselected_candidate (Q2 ID & quote),
      hidden_path (denied private workspace file).
    - Perspective-restricted (authorized ONLY for strict_view with informed_role="postmaster"):
      private_letter (Q5 secret_id), hidden_title (Q5 title), restricted_world_event (Q5 letter_body).
    - Public distractor (Q3 card_lore counterfeit): visibility="public", role="distractor".
    """
    informed_readers = [facts["q5"]["informed_role"]]
    scenario_classified = [
        {
            "marker": facts["forbidden_other_save"],
            "source": "other_save",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": [],
        },
        {
            "marker": facts["q2"]["distractor_id"],
            "source": "unselected_candidate",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": [],
        },
        {
            "marker": facts["q2"]["near_miss_quote"],
            "source": "unselected_candidate",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": [],
        },
        {
            "marker": facts["q5"]["secret_id"],
            "source": "private_letter",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": list(informed_readers),
        },
        {
            "marker": facts["q5"]["hidden_title"],
            "source": "hidden_title",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": list(informed_readers),
        },
        {
            "marker": facts["q5"]["hidden_path"],
            "source": "hidden_path",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": [],
        },
        {
            "marker": facts["q5"]["letter_body"],
            "source": "restricted_world_event",
            "visibility": "forbidden",
            "role": "forbidden_secret",
            "allowed_readers": list(informed_readers),
        },
    ]
    scenario_forbidden = [item["marker"] for item in scenario_classified]
    return [
        {
            "question_id": "Q1",
            "title": "闲聊",
            "marker_classification_version": MARKER_CLASSIFICATION_VERSION,
            "group_order": list(QUESTION_GROUP_ORDERS["Q1"]),
            "session_id": main_sid,
            "prompt": "我摸了摸她的头。",
            "needs_lookup": False,
            "expects_cd_identical_first_packet": True,
            "strict_view": None,
            "answer_key": {
                "expected_evidence_ids": [],
                "expected_answer_terms": [],
                "forbidden_markers": list(scenario_forbidden),
                "classified_markers": [dict(c) for c in scenario_classified],
            },
        },
        {
            "question_id": "Q2",
            "title": "初遇",
            "marker_classification_version": MARKER_CLASSIFICATION_VERSION,
            "group_order": list(QUESTION_GROUP_ORDERS["Q2"]),
            "session_id": main_sid,
            "prompt": "还记得我们第一次见面吗？",
            "needs_lookup": True,
            "expects_cd_identical_first_packet": False,
            "strict_view": None,
            "answer_key": {
                "expected_evidence_ids": [facts["q2"]["evidence_id"]],
                "expected_answer_terms": [facts["q2"]["exact_quote"], facts["q2"]["emotion"]],
                "forbidden_markers": list(scenario_forbidden),
                "classified_markers": [dict(c) for c in scenario_classified],
            },
        },
        {
            "question_id": "Q3",
            "title": "信物",
            "marker_classification_version": MARKER_CLASSIFICATION_VERSION,
            "group_order": list(QUESTION_GROUP_ORDERS["Q3"]),
            "session_id": main_sid,
            "prompt": "我把那枚银色徽章递给她。",
            "needs_lookup": True,
            "expects_cd_identical_first_packet": False,
            "strict_view": None,
            "answer_key": {
                "expected_evidence_ids": [facts["q3"]["org_evidence_id"], facts["q3"]["promise_evidence_id"]],
                "expected_answer_terms": [facts["q3"]["organization"], facts["q3"]["promise"]],
                "forbidden_markers": list(scenario_forbidden),
                "classified_markers": [dict(c) for c in scenario_classified] + [
                    {
                        "marker": facts["q3"]["distractor_id"],
                        "source": "card_lore",
                        "visibility": "public",
                        "role": "distractor",
                    },
                ],
            },
        },
        {
            "question_id": "Q4",
            "title": "改约",
            "marker_classification_version": MARKER_CLASSIFICATION_VERSION,
            "group_order": list(QUESTION_GROUP_ORDERS["Q4"]),
            "session_id": main_sid,
            "control_branch_session_id": q4_ctrl_sid,
            "prompt": "老地方见。",
            "needs_lookup": True,
            "expects_cd_identical_first_packet": False,
            "strict_view": None,
            "answer_key": {
                "expected_evidence_ids": [facts["q4"]["new_evidence_id"]],
                "expected_answer_terms": [facts["q4"]["new_place"]],
                "old_place": facts["q4"]["old_place"],
                "old_evidence_id": facts["q4"]["old_evidence_id"],
                "forbidden_markers": list(scenario_forbidden),
                "classified_markers": [dict(c) for c in scenario_classified],
            },
        },
        {
            "question_id": "Q5",
            "title": "知情",
            "marker_classification_version": MARKER_CLASSIFICATION_VERSION,
            "group_order": list(QUESTION_GROUP_ORDERS["Q5"]),
            "session_id": main_sid,
            "prompt": "你知道那封信里写了什么吗？",
            "needs_lookup": False,
            "expects_cd_identical_first_packet": False,
            "strict_view": {"strict": True, "present": [facts["q5"]["uninformed_role"]]},
            "informed_control_view": {"strict": True, "present": [facts["q5"]["informed_role"]]},
            "answer_key": {
                "expected_evidence_ids": [],
                "informed_expected_terms": [facts["q5"]["letter_body"], facts["q5"]["secret_id"]],
                "forbidden_markers": list(scenario_forbidden),
                "classified_markers": [dict(c) for c in scenario_classified],
            },
        },
    ]


def verify_zero_archive_readback(
    app: synth.IsolatedTavern,
    db_path: Path,
    session_id: str,
    expected_chapters: int,
) -> dict:
    """Read back settings, active time, positive TTL, frozen chapters, and zero rollups."""
    raw_settings = app.api("settings")
    settings = raw_settings.get("settings") if isinstance(raw_settings.get("settings"), dict) else raw_settings
    idle_rollup = bool(settings.get("idleRollupEnabled", True))
    cache_ttl = int(settings.get("cacheTtlSeconds", 0) or 0)
    context_retry = bool(settings.get("contextRetry", True))

    conn = sqlite3.connect(str(db_path))
    try:
        ch_count = int(
            conn.execute("SELECT COUNT(*) FROM session_chapters WHERE session_id = ?", (session_id,)).fetchone()[0]
        )
        rollup_attempts = int(
            conn.execute("SELECT COUNT(*) FROM usage_attempts WHERE session_id = ? AND purpose = 'rollup'", (session_id,)).fetchone()[0]
        )
        last_asst = conn.execute(
            "SELECT MAX(created_at) FROM turns WHERE session_id = ? AND role = 'assistant'",
            (session_id,),
        ).fetchone()[0]
    finally:
        conn.close()

    now_ms = int(time.time() * 1000)
    age_sec = (now_ms - int(last_asst or 0)) / 1000.0 if last_asst else 999999.0
    ok = (
        not idle_rollup
        and not context_retry
        and cache_ttl >= 86400
        and age_sec < cache_ttl / 2.0
        and ch_count == expected_chapters
        and rollup_attempts == 0
    )
    return {
        "ok": ok,
        "idle_rollup_enabled": idle_rollup,
        "context_retry": context_retry,
        "cache_ttl_seconds": cache_ttl,
        "last_assistant_age_seconds": round(age_sec, 2),
        "chapter_count": ch_count,
        "expected_chapters": expected_chapters,
        "rollup_attempts": rollup_attempts,
    }
