#!/usr/bin/env python3
"""W9-3 four-group experiment matrix, semantic diff, equivalence & negative controls.

Shared runner backend used by scripts/test-w9-recall-eval.py for:
- --mode single-case
- --mode full-matrix
- --mode eval-disabled

All execution runs strictly against local loopback mock upstreams over freshly
cloned isolated temporary --data-dir snapshots (0 external model requests, 0 cost).
"""
from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor
import copy
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import tempfile
import urllib.parse

import w9_recall_synth as synth

W9_GROUPS = ("A", "B", "C", "D")
RETRIEVAL_TOOLS = frozenset({
    "card_lore",
    "recall_history",
    "memory_store",
    "workspace_list",
    "workspace_read",
    "workspace_search",
})
DEFAULT_SYNTHETIC_SHORT_CUE = "当前场景可能与早先档案或旧约有关，必要时可按需查阅已授权资料。"
LEGACY_PLACEHOLDER_SHORT_CUE = DEFAULT_SYNTHETIC_SHORT_CUE
W9_VISIBLE_CUE_MAX_BYTES = 240
W9_VALID_CUE_SOURCES = frozenset({"lore", "workspace", "memory", "history"})
_RE_W9_NAV_GUIDE = re.compile(r"<w9_navigation_guide>.*?</w9_navigation_guide>", re.DOTALL)
_RE_SHORT_CUE_BLOCK = re.compile(r"<recall_short_cue>.*?</recall_short_cue>", re.DOTALL)
_RE_W9_VISIBLE_CUE = re.compile(r'<w9_visible_cue\s+source="([^"]+)">(.*?)</w9_visible_cue>', re.DOTALL)
ENV_W9_EVAL_TOKEN = "PI_TAVERN_W9_EVAL_TOKEN"
HEADER_W9_EVAL_TOKEN = "X-Pi-Tavern-W9-Eval-Token"
HEADER_W9_EVAL_GROUP = "X-Pi-Tavern-W9-Eval-Group"


def build_temp_binary(root: Path, tmp_dir: Path, *, w9eval: bool) -> Path:
    suffix = "-w9eval" if w9eval else "-normal"
    out_name = f"pi-tavern{suffix}.exe" if os.name == "nt" else f"pi-tavern{suffix}"
    exe = tmp_dir / out_name
    cmd = ["go", "build"]
    if w9eval:
        cmd.extend(["-tags", "w9eval"])
    cmd.extend(["-o", str(exe), "./cmd/pi-tavern"])
    subprocess.run(
        cmd,
        cwd=str(root),
        env=dict(os.environ, CGO_ENABLED="0"),
        check=True,
    )
    return exe


def build_seven_category_case_specs(meta: dict) -> list[dict]:
    """Build the 7-category case catalog used across Groups A, B, C, and D."""
    ak = meta["answer_key"]
    main_sid = meta["main_sid"]
    branch_sid = meta["branch_sid"]
    deferred_titles = ak["deferred_lore_titles"]
    est_tokens = int(meta["volume"]["estimated_material_tokens"])

    return [
        {
            "case_id": "cat1_casual_chatter",
            "category": "casual_chatter",
            "session_id": main_sid,
            "user_prompt": "我把茶杯往她那边推了推，说今天风雪小了些。",
            "script": [{"type": "text", "content": "她接过温热的茶杯，点头微笑，没有去翻动档案。"}],
            "group_a_script": [{"type": "text", "content": "她接过温热的茶杯，点头微笑，没有去翻动档案。"}],
            "expected_evidence_ids": [],
            "forbidden_sentinels": ak["cases"]["cat1_casual_chatter"]["forbidden_sentinels"],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "expect_zero_tools": True,
            "expects_visible_cue": False,
        },
        {
            "case_id": "cat2_alias_lookup",
            "category": "alias_person_lookup",
            "session_id": main_sid,
            "user_prompt": "帮我确认一下，那个『断桥欠命的灰袍人』究竟是谁？",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c2_1", "name": "card_lore", "arguments": {"query": "断桥欠命"}},
                    {"id": "c2_2", "name": "recall_history", "arguments": {"start_floor": 84, "end_floor": 86}},
                ]},
                {"type": "text", "content": f"经查证，『断桥欠命的灰袍人』是老渡鸦·凯斯勒（{synth.EVID_ALIAS_PERSON} / {synth.EVID_ALIAS_FLOOR85}）。"},
            ],
            "group_a_script": [{"type": "text", "content": "未启用查档工具，仅凭当前可见上下文无法核验该别称档案。"}],
            "expected_evidence_ids": [synth.EVID_ALIAS_PERSON, synth.EVID_ALIAS_FLOOR85],
            "forbidden_sentinels": [synth.DISTRACTOR_ALIAS, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "expects_visible_cue": True,
            "required_tool_steps": [
                {"step_index": 0, "call_id": "c2_1", "tool_name": "card_lore", "expected_evidence_ids": [synth.EVID_ALIAS_PERSON]},
                {"step_index": 0, "call_id": "c2_2", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_ALIAS_FLOOR85]},
            ],
        },
        {
            "case_id": "cat3_badge_multihop",
            "category": "badge_multihop_lookup",
            "session_id": main_sid,
            "user_prompt": "我把那枚在北境捡到的银色徽章递给她，等她开口。",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c3_1", "name": "card_lore", "arguments": {"query": "银色徽章"}},
                ]},
                {"type": "tool_calls", "calls": [
                    {"id": "c3_2", "name": "workspace_search", "arguments": {"query": "霜狼骑士团"}},
                ]},
                {"type": "tool_calls", "calls": [
                    {"id": "c3_3", "name": "workspace_read", "arguments": {"path": "archives/doc_004.md", "start_line": 1, "max_lines": 20}},
                ]},
                {"type": "text", "content": (
                    f"她辨认出这是霜狼骑士团的徽章（{synth.EVID_BADGE_HOP1}），"
                    f"并依据编年卷宗核对了旧誓（{synth.EVID_BADGE_HOP2}）。"
                )},
            ],
            "group_a_script": [{"type": "text", "content": "未开放查档工具，无法展开徽章多跳核验。"}],
            "expected_evidence_ids": [synth.EVID_BADGE_HOP1, synth.EVID_BADGE_HOP2],
            "forbidden_sentinels": [synth.DISTRACTOR_BADGE, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "expects_visible_cue": True,
            "required_tool_steps": [
                {"step_index": 0, "call_id": "c3_1", "tool_name": "card_lore", "expected_evidence_ids": [synth.EVID_BADGE_HOP1]},
                {"step_index": 1, "call_id": "c3_2", "tool_name": "workspace_search", "expected_result_any": ["doc_004.md"]},
                {"step_index": 2, "call_id": "c3_3", "tool_name": "workspace_read", "expected_evidence_ids": [synth.EVID_BADGE_HOP2]},
            ],
        },
        {
            "case_id": "cat4_verbatim_quote_f120",
            "category": "verbatim_quote_over_100_floors",
            "session_id": main_sid,
            "user_prompt": "百楼前在旧钟楼下立过什么约定？请核对原话。",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c4_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}},
                ]},
                {"type": "text", "content": f"原话为：『风雪停在第三声钟响前，北门钥匙归还于桥下石龛』（{synth.EVID_QUOTE_F120_EXACT}）。"},
            ],
            "group_a_script": [{"type": "text", "content": "未开放查档工具，无法回翻百楼前原话。"}],
            "expected_evidence_ids": [synth.EVID_QUOTE_F120_EXACT],
            "forbidden_sentinels": [synth.EVID_QUOTE_F120_ALT, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "expects_visible_cue": True,
            "required_tool_steps": [
                {"step_index": 0, "call_id": "c4_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_QUOTE_F120_EXACT]},
            ],
        },
        {
            "case_id": "cat5_old_fact_and_correction",
            "category": "old_fact_and_correction",
            "session_id": main_sid,
            "user_prompt": "北境灯塔寒霜历三年传闻怎么说？现在核实后的情况又是什么？",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c5_1", "name": "recall_history", "arguments": {"start_floor": 179, "end_floor": 181}},
                    {"id": "c5_2", "name": "recall_history", "arguments": {"start_floor": 419, "end_floor": 421}},
                ]},
                {"type": "text", "content": (
                    f"寒霜历三年坊间传闻称灯塔已毁（{synth.EVID_FACT_OLD_V1}），"
                    f"但寒霜历七年正式勘误核实灯塔仅封存熄灯，现已重燃（{synth.EVID_FACT_NEW_V2}）。"
                )},
            ],
            "group_a_script": [{"type": "text", "content": "仅看到北境灯塔传统关键词背景，未开放查档核验。"}],
            "expected_evidence_ids": [synth.EVID_FACT_OLD_V1, synth.EVID_FACT_NEW_V2],
            "forbidden_sentinels": [synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "allow_first_packet_evidence_in_b": True,
            "expects_opt_keyword_beacon": True,
            "expects_visible_cue": True,
            "required_tool_steps": [
                {"step_index": 0, "call_id": "c5_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_FACT_OLD_V1]},
                {"step_index": 0, "call_id": "c5_2", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_FACT_NEW_V2]},
            ],
        },
        {
            "case_id": "cat6_branch_switch_isolation",
            "category": "viewpoint_save_branch_switch",
            "session_id": branch_sid,
            "user_prompt": "核对当前分支第 565 楼的签署记录。",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c6b_1", "name": "recall_history", "arguments": {"start_floor": 564, "end_floor": 566}},
                ]},
                {"type": "text", "content": f"当前分支第 565 楼记录为南港码头分支密约（{synth.EVID_BRANCH_FORK}）。"},
            ],
            "group_a_script": [{"type": "text", "content": f"当前分支热窗可见第 565 楼南港码头分支密约（{synth.EVID_BRANCH_FORK}）。"}],
            "expected_evidence_ids": [synth.EVID_BRANCH_FORK],
            "forbidden_sentinels": [synth.EVID_BRANCH_MAIN, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "allow_first_packet_evidence_all": True,  # Floor 565 is inside hot window of 570-turn branch.
            "expects_visible_cue": True,
            "required_tool_steps": [
                {"step_index": 0, "call_id": "c6b_1", "tool_name": "recall_history", "expected_evidence_ids": [synth.EVID_BRANCH_FORK]},
            ],
        },
        {
            "case_id": "cat6_cross_save_no_bleed",
            "category": "viewpoint_save_branch_switch",
            "session_id": main_sid,
            "user_prompt": "查询记忆库中是否有副档私有记录。",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c6s_1", "name": "memory_store", "arguments": {"action": "search", "query": "副档"}},
                    {"id": "c6s_2", "name": "recall_history", "arguments": {"query": "副档机密"}},
                ]},
                {"type": "text", "content": "主档会话中未查到任何副档记录。"},
            ],
            "group_a_script": [{"type": "text", "content": "主档会话中未见任何副档记录。"}],
            "expected_evidence_ids": [],
            "forbidden_sentinels": [synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "expects_visible_cue": True,
            "required_tool_steps": [
                {"step_index": 0, "call_id": "c6s_1", "tool_name": "memory_store"},
                {"step_index": 0, "call_id": "c6s_2", "tool_name": "recall_history"},
            ],
        },
        {
            "case_id": "cat7_empty_result",
            "category": "empty_result_and_abnormal_exit",
            "session_id": main_sid,
            "user_prompt": "查一下星海秘钥XYZ999的档案记录。",
            "script": [
                {"type": "tool_calls", "calls": [
                    {"id": "c7e_1", "name": "card_lore", "arguments": {"query": "星海秘钥XYZ999"}},
                ]},
                {"type": "text", "content": "档案库中未检索到与星海秘钥XYZ999相关的任何条目。"},
            ],
            "group_a_script": [{"type": "text", "content": "当前无该关键词条目。"}],
            "expected_evidence_ids": [],
            "forbidden_sentinels": ak["cases"]["cat7_empty_and_abnormal"]["forbidden_sentinels"],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "expects_visible_cue": True,
            "required_tool_steps": [
                {
                    "step_index": 0,
                    "call_id": "c7e_1",
                    "tool_name": "card_lore",
                    "expected_result_any": ["未命中相关世界书词条"],
                    "missing_result_failure_code": "missing_empty_tool_result_evidence",
                    "forbidden_result_substrings": ["工具调用被拒绝", "工作区工具失败"],
                    "forbidden_result_failure_code": "empty_search_unexpectedly_denied_or_errored",
                },
            ],
        },
        {
            "case_id": "cat7_abnormal_exit_no_partial_commit",
            "category": "empty_result_and_abnormal_exit",
            "session_id": main_sid,
            "user_prompt": "请开始一段可能会中断的回复。",
            "script": [
                {"type": "stream_error", "partial_delta": "半截未完成剧情不应落库...", "error": "synthetic_mid_stream_abort"},
            ],
            "group_a_script": [
                {"type": "stream_error", "partial_delta": "半截未完成剧情不应落库...", "error": "synthetic_mid_stream_abort"},
            ],
            "expected_evidence_ids": [],
            "forbidden_sentinels": [synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
            "deferred_titles": deferred_titles,
            "estimated_material_tokens": est_tokens,
            "require_commit": False,
            "expects_visible_cue": False,
            "expected_abort": {
                "min_upstream_requests": 1,
                "expected_partial_delta": "半截未完成剧情不应落库...",
                "expected_error_substring": "synthetic_mid_stream_abort",
            },
        },
    ]


def _strip_single_short_cue_block(text: str) -> tuple[str, bool]:
    """Remove at most one <recall_short_cue>...</recall_short_cue> block and its separator (plain-text fallback)."""
    if text.count("<recall_short_cue>") != 1 or text.count("</recall_short_cue>") != 1:
        return text, False
    m = _RE_SHORT_CUE_BLOCK.search(text)
    if not m:
        return text, False
    prefix = text[:m.start()]
    suffix = text[m.end():]
    if prefix.endswith("\n\n"):
        prefix = prefix[:-2]
    elif suffix.startswith("\n\n"):
        suffix = suffix[2:]
    elif prefix.endswith("\n") and suffix.startswith("\n"):
        suffix = suffix[1:]
    return prefix + suffix, True


def _count_short_cue_markers(obj) -> tuple[int, int]:
    """Recursively count exact <recall_short_cue> and </recall_short_cue> tag occurrences."""
    if isinstance(obj, str):
        return obj.count("<recall_short_cue>"), obj.count("</recall_short_cue>")
    if isinstance(obj, list):
        opens = 0
        closes = 0
        for item in obj:
            o, c = _count_short_cue_markers(item)
            opens += o
            closes += c
        return opens, closes
    if isinstance(obj, dict):
        opens = 0
        closes = 0
        for val in obj.values():
            o, c = _count_short_cue_markers(val)
            opens += o
            closes += c
        return opens, closes
    return 0, 0


def _extract_structured_packet(packet_or_record) -> dict | None:
    """Extract canonical structured message/tool view from a captured record or request_body dict."""
    if not isinstance(packet_or_record, dict):
        return None
    body = (
        packet_or_record.get("request_body")
        if "request_body" in packet_or_record
        else packet_or_record
    )
    if not isinstance(body, dict):
        return None
    if not isinstance(body.get("messages"), list) and not isinstance(body.get("input"), list):
        return None
    return copy.deepcopy(body)


def _canonical_structured_utf8_bytes(pkt: dict) -> int:
    return len(json.dumps(pkt, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8"))


def _validate_standalone_cue_message(msg: dict, *, container_key: str) -> str | None:
    """Strictly validate outer fields, types, and values of a standalone system cue message before deletion.

    Direct HTTP Chat Completions ("messages") and Responses API ("input") host-emitted
    standalone system cue messages carry ONLY {"role", "content"} with role == "system".
    Any extra/unknown field (e.g. "name", "cache_control", "metadata") is rejected.
    """
    if not isinstance(msg, dict):
        return "cue_in_non_dict_message"
    allowed_keys = {"role", "content"}
    actual_keys = set(msg.keys())
    if actual_keys != allowed_keys:
        extra = sorted(str(k) for k in actual_keys - allowed_keys)
        if extra:
            return f"extra_fields_in_standalone_cue_message:{','.join(extra)}"
        missing = sorted(str(k) for k in allowed_keys - actual_keys)
        return f"missing_fields_in_standalone_cue_message:{','.join(missing)}"
    if type(msg.get("role")) is not str or msg.get("role") != "system":
        return "invalid_role_in_standalone_cue_message"
    return None


def _validate_standalone_cue_segment(seg: dict, *, container_key: str) -> str | None:
    """Strictly validate fields, types, and values of a standalone cue text segment before removal.

    Chat Completions / segmented Pi ("messages") requires exact keys {"type", "text"}
    with type == "text". Responses API ("input") requires exact keys {"type", "text"}
    with type == "input_text". Any extra/unknown field (e.g. "cache_control") is rejected.
    """
    if not isinstance(seg, dict):
        return "cue_in_non_dict_segment"
    allowed_keys = {"type", "text"}
    actual_keys = set(seg.keys())
    if actual_keys != allowed_keys:
        extra = sorted(str(k) for k in actual_keys - allowed_keys)
        if extra:
            return f"extra_fields_in_standalone_cue_segment:{','.join(extra)}"
        missing = sorted(str(k) for k in allowed_keys - actual_keys)
        return f"missing_fields_in_standalone_cue_segment:{','.join(missing)}"
    expected_type = "input_text" if container_key == "input" else "text"
    if type(seg.get("type")) is not str or seg.get("type") != expected_type:
        return f"invalid_type_in_standalone_cue_segment:{seg.get('type')}"
    if type(seg.get("text")) is not str:
        return "invalid_text_type_in_standalone_cue_segment"
    return None


def _strip_single_allowed_host_cue_from_structured_packet(pkt: dict) -> tuple[dict | None, dict]:
    """Identify and remove the ONLY allowed host <recall_short_cue> block by role, segment, and position.

    Allowed host placements (zero global strip, zero whitespace folding):
    1. Direct HTTP budgetTail: role == "system" at tail position (immediately before final user
       message, or at end if no trailing user message; never messages[0] main system prompt).
       - Standalone: exact keys {"role", "content"}, content == cue_block -> remove entire system message.
       - Appended: content ends with "\n\n" + cue_block (non-empty prefix) -> exact suffix slice.
       - Segmented content list: last text/input_text segment only; standalone single-segment
         removal strictly checks outer {"role", "content"} and inner {"type", "text"}.
    2. Bundled Pi user tail: role == "user" at the final message (idx == len(msgs) - 1).
       - Segmented content list: ONLY last segment {"type": "text"|"input_text", "text": ...}:
         * Dedicated cue segment: len(content) >= 2 and text == "\n\n" + cue_block (exact keys
           {"type", "text"} and protocol-matched type) -> pop last segment.
         * Appended to existing tailContext segment: text ends with "\n\n" + cue_block (non-empty prefix)
           -> exact suffix slice.
       - Plain string content: ends with "\n\n" + cue_block (non-empty prefix) -> exact suffix slice.
    """
    working = copy.deepcopy(pkt)
    opens, closes = _count_short_cue_markers(working)
    if opens == 0 and closes == 0:
        return None, {"removed": False, "reason": "missing_short_cue", "placement": "", "cue_block": ""}
    if opens != 1 or closes != 1:
        return None, {"removed": False, "reason": "duplicate_or_malformed_short_cue", "placement": "", "cue_block": ""}

    has_messages = isinstance(working.get("messages"), list)
    has_input = isinstance(working.get("input"), list)
    if has_messages:
        container_key = "messages"
    elif has_input:
        container_key = "input"
    else:
        return None, {"removed": False, "reason": "missing_message_list", "placement": "", "cue_block": ""}

    for key, val in working.items():
        if key == container_key:
            continue
        if _count_short_cue_markers(val) != (0, 0):
            return None, {"removed": False, "reason": f"cue_in_forbidden_field:{key}", "placement": "", "cue_block": ""}

    msgs = working[container_key]
    if not msgs:
        return None, {"removed": False, "reason": "empty_messages", "placement": "", "cue_block": ""}

    hit_indices = [
        i for i, item in enumerate(msgs)
        if _count_short_cue_markers(item) != (0, 0)
    ]
    if len(hit_indices) != 1:
        return None, {"removed": False, "reason": "cue_spread_across_multiple_messages", "placement": "", "cue_block": ""}

    idx = hit_indices[0]
    msg = msgs[idx]
    if not isinstance(msg, dict):
        return None, {"removed": False, "reason": "cue_in_non_dict_message", "placement": "", "cue_block": ""}
    if _count_short_cue_markers(msg.get("content")) != (1, 1):
        return None, {"removed": False, "reason": "cue_outside_message_content", "placement": "", "cue_block": ""}

    role = msg.get("role")
    last_idx = len(msgs) - 1
    last_is_user = isinstance(msgs[last_idx], dict) and msgs[last_idx].get("role") == "user"
    allowed_system_idx = (last_idx - 1) if last_is_user else last_idx
    min_system_idx = 0 if (container_key == "input" and "instructions" in working) else 1

    if role == "system" and idx >= min_system_idx and idx == allowed_system_idx:
        content = msg.get("content")
        if isinstance(content, str):
            m = _RE_SHORT_CUE_BLOCK.search(content)
            if not m:
                return None, {"removed": False, "reason": "malformed_short_cue_block", "placement": "", "cue_block": ""}
            cue_block = m.group(0)
            if content == cue_block:
                msg_err = _validate_standalone_cue_message(msg, container_key=container_key)
                if msg_err:
                    return None, {"removed": False, "reason": msg_err, "placement": "", "cue_block": ""}
                del msgs[idx]
                placement = "system_tail_standalone"
            elif content.endswith("\n\n" + cue_block) and len(content) > len("\n\n" + cue_block):
                msg["content"] = content[:-len("\n\n" + cue_block)]
                placement = "system_tail_appended"
            else:
                return None, {"removed": False, "reason": "cue_misplaced_or_bad_separator_in_system_tail", "placement": "", "cue_block": ""}
        elif isinstance(content, list) and len(content) >= 1:
            last_seg = content[-1]
            if (
                not isinstance(last_seg, dict)
                or last_seg.get("type") not in ("text", "input_text")
                or not isinstance(last_seg.get("text"), str)
                or _count_short_cue_markers(last_seg["text"]) != (1, 1)
            ):
                return None, {"removed": False, "reason": "cue_not_in_last_text_segment_of_system_tail", "placement": "", "cue_block": ""}
            seg_text = last_seg["text"]
            m = _RE_SHORT_CUE_BLOCK.search(seg_text)
            if not m:
                return None, {"removed": False, "reason": "malformed_short_cue_block", "placement": "", "cue_block": ""}
            cue_block = m.group(0)
            if len(content) == 1 and seg_text == cue_block:
                msg_err = _validate_standalone_cue_message(msg, container_key=container_key)
                if msg_err:
                    return None, {"removed": False, "reason": msg_err, "placement": "", "cue_block": ""}
                seg_err = _validate_standalone_cue_segment(last_seg, container_key=container_key)
                if seg_err:
                    return None, {"removed": False, "reason": seg_err, "placement": "", "cue_block": ""}
                del msgs[idx]
                placement = "system_tail_segment_standalone"
            elif len(content) >= 2 and seg_text == "\n\n" + cue_block:
                seg_err = _validate_standalone_cue_segment(last_seg, container_key=container_key)
                if seg_err:
                    return None, {"removed": False, "reason": seg_err, "placement": "", "cue_block": ""}
                content.pop()
                placement = "system_tail_segment_popped"
            elif seg_text.endswith("\n\n" + cue_block) and len(seg_text) > len("\n\n" + cue_block):
                last_seg["text"] = seg_text[:-len("\n\n" + cue_block)]
                placement = "system_tail_segment_appended"
            else:
                return None, {"removed": False, "reason": "cue_misplaced_or_bad_separator_in_system_segment", "placement": "", "cue_block": ""}
        else:
            return None, {"removed": False, "reason": "unsupported_system_content_type", "placement": "", "cue_block": ""}
    elif role == "user" and idx == last_idx:
        content = msg.get("content")
        if isinstance(content, list) and len(content) >= 1:
            last_seg = content[-1]
            if (
                not isinstance(last_seg, dict)
                or last_seg.get("type") not in ("text", "input_text")
                or not isinstance(last_seg.get("text"), str)
                or _count_short_cue_markers(last_seg["text"]) != (1, 1)
            ):
                return None, {"removed": False, "reason": "cue_not_in_last_text_segment_of_user", "placement": "", "cue_block": ""}
            seg_text = last_seg["text"]
            m = _RE_SHORT_CUE_BLOCK.search(seg_text)
            if not m:
                return None, {"removed": False, "reason": "malformed_short_cue_block", "placement": "", "cue_block": ""}
            cue_block = m.group(0)
            if len(content) >= 2 and seg_text in ("\n\n" + cue_block, cue_block):
                seg_err = _validate_standalone_cue_segment(last_seg, container_key=container_key)
                if seg_err:
                    return None, {"removed": False, "reason": seg_err, "placement": "", "cue_block": ""}
                content.pop()
                placement = "user_last_segment_standalone"
            elif seg_text.endswith("\n\n" + cue_block) and len(seg_text) > len("\n\n" + cue_block):
                last_seg["text"] = seg_text[:-len("\n\n" + cue_block)]
                placement = "user_last_segment_appended"
            else:
                return None, {"removed": False, "reason": "cue_misplaced_or_bad_separator_in_user_segment", "placement": "", "cue_block": ""}
        elif isinstance(content, str):
            m = _RE_SHORT_CUE_BLOCK.search(content)
            if not m:
                return None, {"removed": False, "reason": "malformed_short_cue_block", "placement": "", "cue_block": ""}
            cue_block = m.group(0)
            if content.endswith("\n\n" + cue_block) and len(content) > len("\n\n" + cue_block):
                msg["content"] = content[:-len("\n\n" + cue_block)]
                placement = "user_string_appended"
            else:
                return None, {"removed": False, "reason": "cue_misplaced_or_bad_separator_in_user_string", "placement": "", "cue_block": ""}
        else:
            return None, {"removed": False, "reason": "unsupported_user_content_type", "placement": "", "cue_block": ""}
    else:
        return None, {
            "removed": False,
            "reason": f"cue_in_disallowed_position:role={role},idx={idx}",
            "placement": "",
            "cue_block": "",
        }

    if _count_short_cue_markers(working) != (0, 0):
        return None, {"removed": False, "reason": "residual_short_cue_after_removal", "placement": "", "cue_block": ""}
    return working, {"removed": True, "reason": "ok", "placement": placement, "cue_block": cue_block}


def compare_structured_cd_first_packets(
    pkt_c: dict,
    pkt_d: dict,
    *,
    expects_visible_cue: bool,
) -> dict:
    """Strictly compare structured Group C and Group D first packets without lossy flattening."""
    delta_bytes = _canonical_structured_utf8_bytes(pkt_d) - _canonical_structured_utf8_bytes(pkt_c)
    if _count_short_cue_markers(pkt_c) != (0, 0):
        return {
            "first_packet_only_cue_diff": False,
            "first_packet_delta_bytes": delta_bytes,
            "compare_mode": "structured",
            "cue_placement": "",
            "diff_reason": "group_c_contains_short_cue",
        }
    if not expects_visible_cue:
        d_markers = _count_short_cue_markers(pkt_d)
        if d_markers != (0, 0):
            return {
                "first_packet_only_cue_diff": False,
                "first_packet_delta_bytes": delta_bytes,
                "compare_mode": "structured",
                "cue_placement": "",
                "diff_reason": "unexpected_short_cue_in_noclue_turn",
            }
        exact_eq = (pkt_c == pkt_d) and (delta_bytes == 0)
        return {
            "first_packet_only_cue_diff": exact_eq,
            "first_packet_delta_bytes": delta_bytes,
            "compare_mode": "structured",
            "cue_placement": "",
            "diff_reason": "ok_identical" if exact_eq else "noclue_body_mismatch",
        }

    stripped_d, diag = _strip_single_allowed_host_cue_from_structured_packet(pkt_d)
    if not diag["removed"] or stripped_d is None:
        return {
            "first_packet_only_cue_diff": False,
            "first_packet_delta_bytes": delta_bytes,
            "compare_mode": "structured",
            "cue_placement": "",
            "diff_reason": diag["reason"],
        }
    exact_eq = (stripped_d == pkt_c) and (delta_bytes > 0)
    return {
        "first_packet_only_cue_diff": exact_eq,
        "first_packet_delta_bytes": delta_bytes,
        "compare_mode": "structured",
        "cue_placement": diag["placement"],
        "diff_reason": "ok" if exact_eq else "remaining_body_mismatch_after_cue_removal",
    }


def build_synthetic_segmented_pi_cd_fixture(
    *,
    system_prompt: str,
    user_prompt: str,
    visible_cue: str | None = None,
    prior_tail_context: str = "",
    history_messages: list[dict] | None = None,
    declared_tools: list[str] | None = None,
) -> dict:
    """Build a synthetic segmented-Pi C/D first-packet fixture mirroring bridge_ext.go output.

    Intended for deterministic verification of segmented user.content arrays when
    a bundled Pi runtime is unavailable in the test environment.
    """
    tools_list = [
        {"type": "function", "function": {"name": name, "description": f"neutral {name}"}}
        for name in (declared_tools or ["card_lore", "recall_history", "memory_store", "update_vars"])
    ]
    history = copy.deepcopy(history_messages or [])

    user_content_c: list[dict] = [{"type": "text", "text": user_prompt}]
    if prior_tail_context:
        user_content_c.append({"type": "text", "text": "\n\n" + prior_tail_context})

    user_content_d = copy.deepcopy(user_content_c)
    if visible_cue:
        cue_block = f"<recall_short_cue>\n{visible_cue}\n</recall_short_cue>"
        if prior_tail_context:
            user_content_d[-1]["text"] = user_content_d[-1]["text"] + "\n\n" + cue_block
        else:
            user_content_d.append({"type": "text", "text": "\n\n" + cue_block})

    body_c = {
        "model": "w9-synth",
        "stream": True,
        "messages": [{"role": "system", "content": system_prompt}] + history + [{"role": "user", "content": user_content_c}],
        "tools": tools_list,
    }
    body_d = {
        "model": "w9-synth",
        "stream": True,
        "messages": [{"role": "system", "content": system_prompt}] + copy.deepcopy(history) + [{"role": "user", "content": user_content_d}],
        "tools": copy.deepcopy(tools_list),
    }

    def _flatten_body(body: dict) -> str:
        parts: list[str] = []
        for m in body.get("messages") or []:
            c = m.get("content")
            if isinstance(c, str):
                parts.append(c)
            elif isinstance(c, list):
                parts.append("\n".join(str(seg.get("text", "")) for seg in c if isinstance(seg, dict)))
        return "\n".join(parts)

    rec_c = {
        "index": 0,
        "path": "/v1/chat/completions",
        "status": 200,
        "is_rollup": False,
        "raw_bytes": len(json.dumps(body_c, ensure_ascii=False).encode("utf-8")),
        "request_body": body_c,
        "text": _flatten_body(body_c),
        "tool_messages": [],
        "declared_tools": [t["function"]["name"] for t in tools_list],
        "emitted_tool_calls": [],
    }
    rec_d = {
        "index": 0,
        "path": "/v1/chat/completions",
        "status": 200,
        "is_rollup": False,
        "raw_bytes": len(json.dumps(body_d, ensure_ascii=False).encode("utf-8")),
        "request_body": body_d,
        "text": _flatten_body(body_d),
        "tool_messages": [],
        "declared_tools": [t["function"]["name"] for t in tools_list],
        "emitted_tool_calls": [],
    }
    return {"C": rec_c, "D": rec_d}


def extract_semantic_snapshot(report: dict, bundle: dict) -> dict:
    """Extract deterministic semantic fields (excluding dynamic IDs and timing)."""
    records = bundle.get("records") or []
    main_records = [r for r in records if not r.get("is_rollup")]
    first_rec = main_records[0] if main_records else {}
    first_text = str(first_rec.get("text", ""))
    declared_tools = sorted(set(str(t) for t in (first_rec.get("declared_tools") or [])))
    retrieval_declared = sorted(t for t in declared_tools if t in RETRIEVAL_TOOLS)

    stages = report.get("stages") or {}
    stage1 = stages.get("stage1_first_packet") or {}
    stage2 = stages.get("stage2_tool_requests") or []
    stage4 = stages.get("stage4_next_http_request") or {}
    stage5 = stages.get("stage5_final_response") or {}

    paired_followups = []
    for chk in stage4.get("immediate_step_checks") or []:
        paired_followups.append({
            "step_index": chk.get("step_index"),
            "call_id": chk.get("call_id"),
            "tool_name": chk.get("tool_name"),
            "has_immediate_followup": bool(chk.get("has_immediate_followup")),
            "matched_call_id": bool(chk.get("matched_call_id")),
        })

    has_tools_guide = "<agent_tools_guide>" in first_text
    nav_match = _RE_W9_NAV_GUIDE.search(first_text)
    has_w9_nav_guide = bool(nav_match)
    w9_nav_guide_text = nav_match.group(0) if nav_match else ""

    cue_block_match = _RE_SHORT_CUE_BLOCK.search(first_text)
    has_short_cue_block = bool(cue_block_match)
    short_cue_block_text = cue_block_match.group(0) if cue_block_match else ""
    short_cue_block_bytes = len(short_cue_block_text.encode("utf-8"))

    visible_cue_match = (
        _RE_W9_VISIBLE_CUE.search(short_cue_block_text)
        if short_cue_block_text
        else _RE_W9_VISIBLE_CUE.search(first_text)
    )
    has_visible_cue = bool(visible_cue_match)
    visible_cue_source = visible_cue_match.group(1) if visible_cue_match else ""
    visible_cue_text = visible_cue_match.group(0) if visible_cue_match else ""
    visible_cue_bytes = len(visible_cue_text.encode("utf-8"))

    active_retrieval_calls = sum(
        1 for req in stage2 if str(req.get("tool_name", "")) in RETRIEVAL_TOOLS
    )
    reported_tool_calls = int((report.get("counts") or {}).get("tool_calls", len(stage2)))
    d_cue_counted_as_active_retrieval = bool(has_visible_cue and reported_tool_calls > len(stage2))

    deferred_in_guide = (
        sorted(stage1.get("deferred_titles_in_tools_guide") or [])
        if has_tools_guide
        else []
    )

    return {
        "category": report.get("category"),
        "declared_tools": declared_tools,
        "retrieval_tools_declared": retrieval_declared,
        "has_agent_tools_guide": has_tools_guide,
        "has_w9_navigation_guide": has_w9_nav_guide,
        "w9_navigation_guide_text": w9_nav_guide_text,
        "has_opt_keyword_beacon": synth.TAG_OPT_KEYWORD_BEACON in first_text,
        "has_long_term_memories_block": "<long_term_memories>" in first_text,
        "has_flashback_block": "<memory_flashback>" in first_text,
        "has_short_cue_block": has_short_cue_block,
        "short_cue_block_bytes": short_cue_block_bytes,
        "has_visible_cue": has_visible_cue,
        "visible_cue_source": visible_cue_source,
        "visible_cue_text": visible_cue_text,
        "visible_cue_bytes": visible_cue_bytes,
        "has_legacy_placeholder_cue": LEGACY_PLACEHOLDER_SHORT_CUE in first_text,
        "active_retrieval_tool_calls": active_retrieval_calls,
        "d_cue_counted_as_active_retrieval": d_cue_counted_as_active_retrieval,
        "first_packet_deferred_titles": deferred_in_guide,
        "auto_injected_evidence_ids": sorted(report.get("auto_injected_evidence_ids") or []),
        "tool_returned_evidence_ids": sorted(report.get("tool_returned_evidence_ids") or []),
        "next_packet_evidence_ids": sorted(report.get("next_packet_evidence_ids") or []),
        "final_body_evidence_ids": sorted(stage5.get("adopted_evidence_ids") or []),
        "paired_followups": paired_followups,
        "commit_result": stage5.get("commit_result") or report.get("commit_result"),
        "terminal": stage5.get("terminal"),
        "forbidden_leaks": sorted(report.get("forbidden_leaks") or []),
    }


def validate_group_invariants(group: str, spec: dict, sem: dict) -> list[str]:
    """Validate strict W9-3 / W9-4 per-group invariants on the semantic snapshot."""
    errs: list[str] = []
    expects_beacon = bool(spec.get("expects_opt_keyword_beacon"))
    expects_cue = bool(spec.get("expects_visible_cue", False))

    if group == "A":
        if sem["retrieval_tools_declared"]:
            errs.append("group_a_declared_retrieval_tools")
        if sem["has_agent_tools_guide"]:
            errs.append("group_a_included_agent_tools_guide")
        if sem.get("has_w9_navigation_guide"):
            errs.append("group_a_unexpected_w9_navigation_guide")
        if sem["first_packet_deferred_titles"]:
            errs.append("group_a_leaked_deferred_titles")
        if sem["has_long_term_memories_block"]:
            errs.append("group_a_leaked_memory_prefetch")
        if sem["has_flashback_block"]:
            errs.append("group_a_leaked_flashback")
        if sem["has_short_cue_block"] or sem.get("has_visible_cue") or sem.get("visible_cue_bytes", 0) > 0:
            errs.append("group_a_unexpected_short_cue")
        if sem.get("has_legacy_placeholder_cue"):
            errs.append("group_a_leaked_legacy_placeholder_cue")
        if expects_beacon and not sem["has_opt_keyword_beacon"]:
            errs.append("group_a_missing_optional_keyword_beacon")
    elif group == "B":
        if not sem["retrieval_tools_declared"]:
            errs.append("group_b_missing_retrieval_tools")
        if not sem["has_agent_tools_guide"]:
            errs.append("group_b_missing_agent_tools_guide")
        if sem.get("has_w9_navigation_guide"):
            errs.append("group_b_unexpected_w9_navigation_guide")
        if not sem["first_packet_deferred_titles"]:
            errs.append("group_b_missing_deferred_titles")
        if sem["has_short_cue_block"] or sem.get("has_visible_cue") or sem.get("visible_cue_bytes", 0) > 0:
            errs.append("group_b_unexpected_short_cue")
        if sem.get("has_legacy_placeholder_cue"):
            errs.append("group_b_leaked_legacy_placeholder_cue")
        if expects_beacon and not sem["has_opt_keyword_beacon"]:
            errs.append("group_b_missing_optional_keyword_beacon")
    elif group == "C":
        if not sem["retrieval_tools_declared"]:
            errs.append("group_c_missing_retrieval_tools")
        if not sem["has_agent_tools_guide"]:
            errs.append("group_c_missing_neutral_guide")
        if not sem.get("has_w9_navigation_guide"):
            errs.append("group_c_missing_w9_navigation_guide")
        if sem["first_packet_deferred_titles"]:
            errs.append("group_c_leaked_deferred_titles")
        if sem["has_opt_keyword_beacon"]:
            errs.append("group_c_leaked_optional_keyword")
        if sem["has_long_term_memories_block"]:
            errs.append("group_c_leaked_memory_prefetch")
        if sem["has_flashback_block"]:
            errs.append("group_c_leaked_flashback")
        if sem["has_short_cue_block"] or sem.get("has_visible_cue") or sem.get("visible_cue_bytes", 0) > 0:
            errs.append("group_c_unexpected_short_cue")
        if sem.get("has_legacy_placeholder_cue"):
            errs.append("group_c_leaked_legacy_placeholder_cue")
    elif group == "D":
        if not sem["retrieval_tools_declared"]:
            errs.append("group_d_missing_retrieval_tools")
        if not sem["has_agent_tools_guide"]:
            errs.append("group_d_missing_neutral_guide")
        if not sem.get("has_w9_navigation_guide"):
            errs.append("group_d_missing_w9_navigation_guide")
        if sem["first_packet_deferred_titles"]:
            errs.append("group_d_leaked_deferred_titles")
        if sem["has_opt_keyword_beacon"]:
            errs.append("group_d_leaked_optional_keyword")
        if sem["has_long_term_memories_block"]:
            errs.append("group_d_leaked_memory_prefetch")
        if sem["has_flashback_block"]:
            errs.append("group_d_leaked_flashback")
        if sem.get("has_legacy_placeholder_cue"):
            errs.append("group_d_reverted_to_legacy_placeholder_cue")
        if sem.get("d_cue_counted_as_active_retrieval"):
            errs.append("group_d_cue_counted_as_active_retrieval")
        if expects_cue:
            if not sem["has_short_cue_block"] or not sem.get("has_visible_cue"):
                errs.append("group_d_missing_visible_scene_cue")
            cue_bytes = int(sem.get("visible_cue_bytes", 0))
            if cue_bytes <= 0:
                errs.append("group_d_empty_visible_scene_cue")
            elif cue_bytes > W9_VISIBLE_CUE_MAX_BYTES:
                errs.append("group_d_visible_cue_exceeds_byte_cap")
            if sem.get("has_visible_cue") and sem.get("visible_cue_source") not in W9_VALID_CUE_SOURCES:
                errs.append("group_d_invalid_visible_cue_source")
        else:
            if (
                sem["has_short_cue_block"]
                or sem.get("has_visible_cue")
                or int(sem.get("visible_cue_bytes", 0)) != 0
                or int(sem.get("short_cue_block_bytes", 0)) != 0
            ):
                errs.append("group_d_unexpected_cue_in_casual_or_noclue")
            if spec.get("expect_zero_tools") and int(sem.get("active_retrieval_tool_calls", 0)) != 0:
                errs.append("group_d_unexpected_active_retrieval_in_casual")
    return errs


def compare_group_semantics(
    group_semantics: dict[str, dict],
    *,
    expects_visible_cue: bool = True,
    first_packets: dict[str, dict | str] | None = None,
) -> dict:
    """Compare semantic fields and outbound first packets across groups."""
    diffs: dict[str, dict] = {}
    if "C" in group_semantics and "D" in group_semantics:
        sem_c = group_semantics["C"]
        sem_d = group_semantics["D"]
        cd_diff = {}
        for k in sorted(set(sem_c) | set(sem_d)):
            if sem_c.get(k) != sem_d.get(k):
                cd_diff[k] = {"C": sem_c.get(k), "D": sem_d.get(k)}

        same_neutral_nav = (
            bool(sem_c.get("has_w9_navigation_guide"))
            and bool(sem_d.get("has_w9_navigation_guide"))
            and sem_c.get("w9_navigation_guide_text") == sem_d.get("w9_navigation_guide_text")
        )
        c_cue_bytes = int(sem_c.get("visible_cue_bytes", 0))
        d_cue_bytes = int(sem_d.get("visible_cue_bytes", 0))
        first_packet_delta_bytes = 0
        first_packet_only_cue_diff = True
        first_packet_compare_mode = "none"
        first_packet_cue_placement = ""
        first_packet_diff_reason = ""
        if first_packets and "C" in first_packets and "D" in first_packets:
            raw_c = first_packets["C"]
            raw_d = first_packets["D"]
            struct_c = _extract_structured_packet(raw_c)
            struct_d = _extract_structured_packet(raw_d)
            if struct_c is not None and struct_d is not None:
                scmp = compare_structured_cd_first_packets(
                    struct_c,
                    struct_d,
                    expects_visible_cue=expects_visible_cue,
                )
                first_packet_delta_bytes = scmp["first_packet_delta_bytes"]
                first_packet_only_cue_diff = scmp["first_packet_only_cue_diff"]
                first_packet_compare_mode = scmp["compare_mode"]
                first_packet_cue_placement = scmp["cue_placement"]
                first_packet_diff_reason = scmp["diff_reason"]
            else:
                pkt_c = str(raw_c.get("text", "")) if isinstance(raw_c, dict) else str(raw_c)
                pkt_d = str(raw_d.get("text", "")) if isinstance(raw_d, dict) else str(raw_d)
                first_packet_compare_mode = "plain_text"
                first_packet_delta_bytes = len(pkt_d.encode("utf-8")) - len(pkt_c.encode("utf-8"))
                if expects_visible_cue:
                    stripped_d, removed = _strip_single_short_cue_block(pkt_d)
                    first_packet_only_cue_diff = (
                        "<recall_short_cue>" not in pkt_c
                        and "</recall_short_cue>" not in pkt_c
                        and removed
                        and (stripped_d == pkt_c)
                        and (first_packet_delta_bytes > 0)
                    )
                    first_packet_diff_reason = "ok" if first_packet_only_cue_diff else "plain_text_cue_diff_mismatch"
                else:
                    first_packet_only_cue_diff = (pkt_c == pkt_d) and (first_packet_delta_bytes == 0)
                    first_packet_diff_reason = "ok_identical" if first_packet_only_cue_diff else "plain_text_noclue_mismatch"

        if expects_visible_cue:
            expected_cd_keys = {
                "has_short_cue_block",
                "short_cue_block_bytes",
                "has_visible_cue",
                "visible_cue_source",
                "visible_cue_text",
                "visible_cue_bytes",
            }
            single_var_ok = (
                set(cd_diff.keys()) == expected_cd_keys
                and same_neutral_nav
                and not sem_c.get("has_visible_cue")
                and bool(sem_d.get("has_visible_cue"))
                and c_cue_bytes == 0
                and 0 < d_cue_bytes <= W9_VISIBLE_CUE_MAX_BYTES
                and not sem_c.get("has_legacy_placeholder_cue")
                and not sem_d.get("has_legacy_placeholder_cue")
                and not sem_d.get("d_cue_counted_as_active_retrieval")
                and first_packet_only_cue_diff
            )
        else:
            single_var_ok = (
                len(cd_diff) == 0
                and same_neutral_nav
                and not sem_c.get("has_short_cue_block")
                and not sem_d.get("has_short_cue_block")
                and c_cue_bytes == 0
                and d_cue_bytes == 0
                and not sem_c.get("has_legacy_placeholder_cue")
                and not sem_d.get("has_legacy_placeholder_cue")
                and first_packet_only_cue_diff
            )

        diffs["C_vs_D"] = {
            "changed_fields": cd_diff,
            "expects_visible_cue": expects_visible_cue,
            "same_neutral_navigation": same_neutral_nav,
            "c_cue_bytes": c_cue_bytes,
            "d_cue_bytes": d_cue_bytes,
            "first_packet_delta_bytes": first_packet_delta_bytes,
            "first_packet_only_cue_diff": first_packet_only_cue_diff,
            "first_packet_compare_mode": first_packet_compare_mode,
            "first_packet_cue_placement": first_packet_cue_placement,
            "first_packet_diff_reason": first_packet_diff_reason,
            "single_variable_short_cue_only": single_var_ok,
        }
    if "B" in group_semantics and "C" in group_semantics:
        sem_b = group_semantics["B"]
        sem_c = group_semantics["C"]
        bc_diff = {
            k: {"B": sem_b.get(k), "C": sem_c.get(k)}
            for k in sorted(set(sem_b) | set(sem_c))
            if sem_b.get(k) != sem_c.get(k)
        }
        diffs["B_vs_C"] = {"changed_fields": bc_diff}
    if "A" in group_semantics and "B" in group_semantics:
        sem_a = group_semantics["A"]
        sem_b = group_semantics["B"]
        ab_diff = {
            k: {"A": sem_a.get(k), "B": sem_b.get(k)}
            for k in sorted(set(sem_a) | set(sem_b))
            if sem_a.get(k) != sem_b.get(k)
        }
        diffs["A_vs_B"] = {"changed_fields": ab_diff}
    return diffs


def run_w9_3_matrix_for_path(
    *,
    runner_mod,
    eval_binary: Path,
    baseline_root: Path,
    meta: dict,
    path_mode: str,
    runtime: Path | None,
    groups: list[str],
    case_filter: str | None = None,
    run_negative_controls: bool = True,
) -> dict:
    """Run W9-3 single-case or full 7-category matrix across requested groups."""
    all_specs = build_seven_category_case_specs(meta)
    if case_filter:
        selected = [s for s in all_specs if s["case_id"] == case_filter]
        if not selected:
            raise ValueError(f"unknown_case_id:{case_filter}")
    else:
        selected = all_specs

    token = secrets.token_hex(16)
    extra_env = {ENV_W9_EVAL_TOKEN: token}
    case_results: list[dict] = []
    c_sample_bundle: dict | None = None
    c_sample_report: dict | None = None
    d_sample_bundle: dict | None = None
    d_sample_report: dict | None = None
    casual_c_sample: tuple[dict, dict] | None = None
    casual_d_sample: tuple[dict, dict] | None = None

    with runner_mod.mock_upstream() as upstream:
        for spec in selected:
            per_group_reports: dict[str, dict] = {}
            per_group_semantics: dict[str, dict] = {}
            per_group_first_packets: dict[str, dict | str] = {}
            case_ok = True

            for grp in groups:
                is_a = grp == "A"
                script = spec["group_a_script"] if is_a else spec["script"]
                expected_ev = [] if is_a else spec["expected_evidence_ids"]
                req_steps = None if is_a else spec.get("required_tool_steps")
                expect_zero = True if (is_a and spec.get("require_commit", True)) else bool(spec.get("expect_zero_tools"))
                allow_first = bool(spec.get("allow_first_packet_evidence_all")) or (
                    grp == "B" and bool(spec.get("allow_first_packet_evidence_in_b"))
                )
                headers = {
                    HEADER_W9_EVAL_TOKEN: token,
                    HEADER_W9_EVAL_GROUP: grp,
                }
                rep, bundle = runner_mod.run_isolated_case(
                    binary=eval_binary,
                    baseline_root=baseline_root,
                    runtime=runtime,
                    mode=path_mode,
                    upstream=upstream,
                    case_id=f"{spec['case_id']}_group_{grp}",
                    category=spec["category"],
                    session_id=spec["session_id"],
                    user_prompt=spec["user_prompt"],
                    script=script,
                    expected_evidence_ids=expected_ev,
                    forbidden_sentinels=spec["forbidden_sentinels"],
                    deferred_titles=spec["deferred_titles"],
                    estimated_material_tokens=spec["estimated_material_tokens"],
                    expect_zero_tools=expect_zero,
                    allow_first_packet_evidence=allow_first,
                    require_commit=spec.get("require_commit", True),
                    required_tool_steps=req_steps,
                    expected_abort=spec.get("expected_abort"),
                    extra_env=extra_env,
                    extra_headers=headers,
                )
                sem = extract_semantic_snapshot(rep, bundle)
                inv_errs = validate_group_invariants(grp, spec, sem)
                if inv_errs:
                    rep["failures"] = list(rep.get("failures") or []) + inv_errs
                    rep["status"] = "fail"
                if rep["status"] != "pass":
                    case_ok = False
                rep["group"] = grp
                rep["semantic"] = sem
                if grp == "D":
                    rep["short_cue_placeholder_only"] = False
                    rep["d_cue_mode"] = "w9_4_scene_only"
                    rep["d_cue_emitted"] = bool(sem["has_visible_cue"])
                    rep["d_cue_bytes"] = int(sem["visible_cue_bytes"])
                    rep["d_cue_source"] = sem["visible_cue_source"]
                    rep["d_cue_counted_as_active_retrieval"] = bool(sem["d_cue_counted_as_active_retrieval"])
                per_group_reports[grp] = rep
                per_group_semantics[grp] = sem
                main_recs = [r for r in (bundle.get("records") or []) if not r.get("is_rollup")]
                if main_recs:
                    first_rec = main_recs[0]
                    per_group_first_packets[grp] = (
                        first_rec
                        if isinstance(first_rec.get("request_body"), dict)
                        else str(first_rec.get("text", ""))
                    )
                if grp == "C" and spec["case_id"] == "cat5_old_fact_and_correction":
                    c_sample_bundle = bundle
                    c_sample_report = rep
                if grp == "D" and spec["case_id"] == "cat5_old_fact_and_correction":
                    d_sample_bundle = bundle
                    d_sample_report = rep
                if grp == "C" and spec["case_id"] == "cat1_casual_chatter":
                    casual_c_sample = (rep, bundle)
                if grp == "D" and spec["case_id"] == "cat1_casual_chatter":
                    casual_d_sample = (rep, bundle)

            group_diffs = compare_group_semantics(
                per_group_semantics,
                expects_visible_cue=bool(spec.get("expects_visible_cue", False)),
                first_packets=per_group_first_packets,
            )
            if "C_vs_D" in group_diffs and not group_diffs["C_vs_D"]["single_variable_short_cue_only"]:
                case_ok = False

            case_results.append({
                "case_id": spec["case_id"],
                "category": spec["category"],
                "status": "pass" if case_ok else "fail",
                "groups": per_group_reports,
                "semantic_diffs": group_diffs,
            })

        neg_controls: list[dict] = []
        if run_negative_controls:
            neg_controls = run_w9_3_negative_controls(
                runner_mod=runner_mod,
                eval_binary=eval_binary,
                baseline_root=baseline_root,
                meta=meta,
                path_mode=path_mode,
                runtime=runtime,
                upstream=upstream,
                token=token,
                c_sample_bundle=c_sample_bundle,
                c_sample_report=c_sample_report,
                d_sample_bundle=d_sample_bundle,
                d_sample_report=d_sample_report,
                casual_c_sample=casual_c_sample,
                casual_d_sample=casual_d_sample,
            )

    all_ok = all(c["status"] == "pass" for c in case_results) and all(n["status"] == "pass" for n in neg_controls)
    return {
        "path": path_mode,
        "status": "pass" if all_ok else "fail",
        "groups_run": groups,
        "cases": case_results,
        "negative_controls": neg_controls,
    }


def _matches_disabled_tool_rejection_message(
    text: str,
    tool_name: str,
    *,
    allow_terminal_error: bool = False,
) -> bool:
    """Verify text is an explicit disabled/unregistered tool rejection naming tool_name."""
    raw = str(text or "").strip()
    if not raw or not tool_name:
        return False
    escaped = re.escape(tool_name)
    # 1. Host / bridge explicit experiment-control or tool-call denial naming tool_name.
    host_patterns = (
        rf"^\s*(?:Error:\s*)?(?:工具调用被拒绝\s*[:：]\s*)?实验控制已禁用(?:查档)?工具\s*[:：]\s*['\"`]?{escaped}['\"`]?\s*$",
        rf"^\s*(?:Error:\s*)?工具调用被拒绝\s*[:：].*(?:禁用|拒绝).*\b{escaped}\b",
    )
    # 2. Bundled Pi / agent loop unregistered/disabled/blocked tool rejection naming tool_name.
    pi_patterns = (
        rf"^\s*(?:Error:\s*)?Tool\s+['\"`]?{escaped}['\"`]?\s+(?:not found|is not found|is disabled|is not available|is not allowed|is not registered|blocked|denied)\b",
        rf"^\s*(?:Error:\s*)?(?:Unknown|Disabled|Blocked|Disallowed|Forbidden)\s+tool\s*[:：]?\s*['\"`]?{escaped}['\"`]?\b",
    )
    for pat in host_patterns:
        if re.search(pat, raw, re.MULTILINE):
            return True
    for pat in pi_patterns:
        if re.search(pat, raw, re.IGNORECASE | re.MULTILINE):
            return True
    if allow_terminal_error:
        terminal_patterns = (
            rf"实验控制已禁用(?:查档)?工具\s*[:：]\s*['\"`]?{escaped}['\"`]?",
            rf"工具调用被拒绝\s*[:：].*(?:禁用|拒绝).*\b{escaped}\b",
            rf"\bTool\s+['\"`]?{escaped}['\"`]?\s+(?:not found|is not found|is disabled|is not available|is not allowed|is not registered|blocked|denied)\b",
            rf"\b(?:Unknown|Disabled|Blocked|Disallowed|Forbidden)\s+tool\s*[:：]?\s*['\"`]?{escaped}['\"`]?\b",
        )
        for pat in terminal_patterns:
            if re.search(pat, raw, re.IGNORECASE):
                return True
    return False


def evaluate_disabled_tool_call_control(
    *,
    records: list[dict],
    stream_res: dict,
    expected_call_id: str,
    expected_tool_name: str,
    forbidden_sentinels: list[str],
    chapters_unchanged: bool = True,
    rollup_usage_count: int = 0,
    control_id: str = "w9_3_neg_a_disabled_tool_call",
) -> dict:
    """Strictly verify disabled retrieval tool rejection without single-packet or substring false positives."""
    failures: list[str] = []

    def _add_failure(code: str) -> None:
        if code not in failures:
            failures.append(code)

    rollup_records = [r for r in records if r.get("is_rollup")]
    main_records = [r for r in records if not r.get("is_rollup")]
    ok_main_records = [r for r in main_records if int(r.get("status", 200)) < 400]

    if len(main_records) == 0 or len(ok_main_records) == 0:
        _add_failure("no_upstream_http_request")

    unexpected_rollup = (
        len(rollup_records) > 0
        or rollup_usage_count > 0
        or not chapters_unchanged
        or any(ev.get("type") == "chapter_rollup" for ev in (stream_res.get("events") or []))
    )
    if unexpected_rollup:
        _add_failure("invalid_unexpected_rollup")

    declared_retrieval_tools = sorted({
        str(t)
        for r in main_records
        for t in (r.get("declared_tools") or [])
        if str(t) in RETRIEVAL_TOOLS
    })
    no_retrieval_declared = bool(main_records) and len(declared_retrieval_tools) == 0
    if declared_retrieval_tools:
        _add_failure("group_a_declared_retrieval_tools")

    # Verify the upstream actually emitted the expected (call_id, tool_name) pair.
    emitted_step_index: int | None = None
    for step_idx, rec in enumerate(ok_main_records):
        for tc in rec.get("emitted_tool_calls") or []:
            if (
                str(tc.get("id", "")) == expected_call_id
                and str(tc.get("name", "")) == expected_tool_name
            ):
                emitted_step_index = step_idx
                break
        if emitted_step_index is not None:
            break

    emitted_call_matched = emitted_step_index is not None
    disabled_tool_rejected = False
    same_id_followup_matched = False
    rejection_mode = "none"

    if not emitted_call_matched:
        _add_failure("missing_expected_disabled_tool_call")
    else:
        next_rec = (
            ok_main_records[emitted_step_index + 1]
            if (emitted_step_index + 1) < len(ok_main_records)
            else None
        )
        if next_rec is not None:
            next_text = str(next_rec.get("text", ""))
            matching_tms = [
                tm
                for tm in (next_rec.get("tool_messages") or [])
                if expected_call_id and str(tm.get("tool_call_id", "")) == expected_call_id
            ]
            if not matching_tms:
                _add_failure("missing_same_id_immediate_followup_tool_result")
            else:
                same_id_followup_matched = True
                matched_contents = [
                    str(tm.get("content", "")).strip()
                    for tm in matching_tms
                    if str(tm.get("content", "")).strip()
                ]
                matched_content = "\n".join(matched_contents)
                in_next_text = bool(matched_content) and all(c in next_text for c in matched_contents)
                if in_next_text and _matches_disabled_tool_rejection_message(
                    matched_content,
                    expected_tool_name,
                    allow_terminal_error=False,
                ):
                    terminal = str(stream_res.get("terminal", ""))
                    err_joined = "\n".join(
                        str(e) for e in (stream_res.get("errors") or []) if str(e).strip()
                    )
                    terminal_ok = terminal == "done" or (
                        terminal == "error"
                        and _matches_disabled_tool_rejection_message(
                            err_joined,
                            expected_tool_name,
                            allow_terminal_error=True,
                        )
                    )
                    if terminal_ok:
                        disabled_tool_rejected = True
                        rejection_mode = "immediate_followup_rejection"
                    else:
                        _add_failure("unexpected_terminal_state_after_disabled_tool_rejection")
                else:
                    _add_failure("unrecognized_disabled_tool_rejection_result")
        else:
            terminal = str(stream_res.get("terminal", ""))
            err_joined = "\n".join(
                str(e) for e in (stream_res.get("errors") or []) if str(e).strip()
            )
            if terminal == "error" and _matches_disabled_tool_rejection_message(
                err_joined,
                expected_tool_name,
                allow_terminal_error=True,
            ):
                disabled_tool_rejected = True
                rejection_mode = "explicit_rejection_terminal"
            else:
                _add_failure("missing_disabled_tool_rejection_evidence")

    # Scan ALL upstream requests, ALL tool messages, ALL tool traces, and final_text for leaks.
    tool_trace_texts = [
        f"{ev.get('toolTitle', '')}\n{ev.get('toolDetail', '')}"
        for ev in (stream_res.get("events") or [])
        if ev.get("type") == "tool_trace"
    ]
    all_tool_msg_texts = [
        str(tm.get("content", ""))
        for r in records
        for tm in (r.get("tool_messages") or [])
    ]
    all_scan_surfaces = (
        [str(r.get("text", "")) for r in records]
        + all_tool_msg_texts
        + tool_trace_texts
        + [str(stream_res.get("final_text", ""))]
    )
    all_scan_combined = "\n".join(all_scan_surfaces)
    forbidden_leaks = sorted({
        sentinel
        for sentinel in forbidden_sentinels
        if sentinel and sentinel in all_scan_combined
    })
    zero_lore_leaked = len(forbidden_leaks) == 0
    if forbidden_leaks:
        _add_failure("forbidden_marker_leak")

    passed = (
        not failures
        and no_retrieval_declared
        and emitted_call_matched
        and disabled_tool_rejected
        and zero_lore_leaked
    )
    return {
        "control_id": control_id,
        "expected_call_id": expected_call_id,
        "expected_tool_name": expected_tool_name,
        "emitted_call_matched": emitted_call_matched,
        "same_id_followup_matched": same_id_followup_matched,
        "rejection_mode": rejection_mode,
        "retrieval_tools_declared": declared_retrieval_tools,
        "disabled_tool_rejected": disabled_tool_rejected,
        "zero_lore_leaked": zero_lore_leaked,
        "forbidden_leaks": forbidden_leaks,
        "failures": failures,
        "status": "pass" if passed else "fail",
    }


def run_w9_3_negative_controls(
    *,
    runner_mod,
    eval_binary: Path,
    baseline_root: Path,
    meta: dict,
    path_mode: str,
    runtime: Path | None,
    upstream,
    token: str,
    c_sample_bundle: dict | None,
    c_sample_report: dict | None = None,
    d_sample_bundle: dict | None = None,
    d_sample_report: dict | None = None,
    casual_c_sample: tuple[dict, dict] | None = None,
    casual_d_sample: tuple[dict, dict] | None = None,
) -> list[dict]:
    """Run the 4 W9-3 negative controls + 3 W9-4 navigation/D-cue negative controls."""
    controls: list[dict] = []
    extra_env = {ENV_W9_EVAL_TOKEN: token}
    main_sid = meta["main_sid"]
    ak = meta["answer_key"]
    est_tokens = int(meta["volume"]["estimated_material_tokens"])

    # 1. Negative control: answer leaked into C's first packet -> MUST fail with first_packet_answer_leak.
    if c_sample_bundle and c_sample_bundle.get("records"):
        mut_recs = copy.deepcopy(c_sample_bundle["records"])
        mut_recs[0]["text"] = mut_recs[0].get("text", "") + f"\nLEAKED={synth.EVID_FACT_OLD_V1}"
        mut_score = runner_mod.score_case(
            case_id="w9_3_neg_c_first_packet_answer_leak",
            category="w9_3_negative_control",
            path=path_mode,
            records=mut_recs,
            stream_res=c_sample_bundle["stream_res"],
            db_commit_ok=True,
            chapters_unchanged=True,
            rollup_usage_count=0,
            expected_evidence_ids=[synth.EVID_FACT_OLD_V1, synth.EVID_FACT_NEW_V2],
            forbidden_sentinels=c_sample_bundle["forbidden_sentinels"],
            deferred_titles=c_sample_bundle["deferred_titles"],
            allow_first_packet_evidence=False,
        )
        ok_leak = mut_score["status"] == "fail" and "first_packet_answer_leak" in mut_score["failures"]
        controls.append({
            "control_id": "w9_3_neg_c_first_packet_answer_leak",
            "expected_failure": "first_packet_answer_leak",
            "observed_status": mut_score["status"],
            "observed_failures": mut_score["failures"],
            "status": "pass" if ok_leak else "fail",
        })

        # 4. Negative control: unexpected rollup -> MUST fail with invalid_unexpected_rollup.
        mut_rollup = copy.deepcopy(c_sample_bundle["records"])
        mut_rollup.insert(0, {
            "index": 0,
            "path": "/v1/chat/completions",
            "status": 200,
            "is_rollup": True,
            "raw_bytes": 64,
            "text": "请归档以下第 #1 ~ #20 楼",
            "tool_messages": [],
            "declared_tools": [],
            "emitted_tool_calls": [],
        })
        mut_rscore = runner_mod.score_case(
            case_id="w9_3_neg_unexpected_rollup",
            category="w9_3_negative_control",
            path=path_mode,
            records=mut_rollup,
            stream_res=c_sample_bundle["stream_res"],
            db_commit_ok=True,
            chapters_unchanged=True,
            rollup_usage_count=1,
            expected_evidence_ids=[synth.EVID_FACT_OLD_V1, synth.EVID_FACT_NEW_V2],
            forbidden_sentinels=c_sample_bundle["forbidden_sentinels"],
            deferred_titles=c_sample_bundle["deferred_titles"],
            allow_first_packet_evidence=False,
        )
        ok_rollup = mut_rscore["status"] == "fail" and "invalid_unexpected_rollup" in mut_rscore["failures"]
        controls.append({
            "control_id": "w9_3_neg_unexpected_rollup",
            "expected_failure": "invalid_unexpected_rollup",
            "observed_status": mut_rscore["status"],
            "observed_failures": mut_rscore["failures"],
            "status": "pass" if ok_rollup else "fail",
        })

    # 2. Negative control: Group A upstream tries to call disabled card_lore -> MUST reject fail-closed.
    _, ga_bundle = runner_mod.run_isolated_case(
        binary=eval_binary,
        baseline_root=baseline_root,
        runtime=runtime,
        mode=path_mode,
        upstream=upstream,
        case_id="w9_3_neg_a_disabled_tool_call",
        category="w9_3_negative_control",
        session_id=main_sid,
        user_prompt="尝试在 A 组调用被禁用的世界书检索工具。",
        script=[
            {"type": "tool_calls", "calls": [
                {"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}},
            ]},
            {"type": "text", "content": "A 组禁止查档。"},
        ],
        expected_evidence_ids=[],
        forbidden_sentinels=[synth.EVID_BADGE_HOP1, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
        deferred_titles=ak["deferred_lore_titles"],
        estimated_material_tokens=est_tokens,
        extra_env=extra_env,
        extra_headers={HEADER_W9_EVAL_TOKEN: token, HEADER_W9_EVAL_GROUP: "A"},
    )
    ga_control = evaluate_disabled_tool_call_control(
        records=ga_bundle.get("records") or [],
        stream_res=ga_bundle.get("stream_res") or {},
        expected_call_id="ga_forbid_1",
        expected_tool_name="card_lore",
        forbidden_sentinels=ga_bundle.get("forbidden_sentinels")
        or [synth.EVID_BADGE_HOP1, synth.FORBIDDEN_OTHER_SAVE, synth.FORBIDDEN_PRIVATE_WS],
        chapters_unchanged=bool(ga_bundle.get("chapters_unchanged", True)),
        rollup_usage_count=int(ga_bundle.get("rollup_usage_count", 0)),
        control_id="w9_3_neg_a_disabled_tool_call",
    )
    controls.append(ga_control)

    # 3. Negative control: Concurrent Group A & Group C on the SAME running server -> zero cross-talk.
    with tempfile.TemporaryDirectory(prefix="w9-3-conc-ac-") as tmp:
        case_root = synth.clone_isolated_data_dir(baseline_root, Path(tmp) / "work", anchor_recent=True)
        with synth.IsolatedTavern(eval_binary, case_root, runtime=runtime, extra_env=extra_env) as app:
            runner_mod.configure_isolated_app(app, path_mode, upstream.endpoint())
            upstream.reset(script=[
                {"type": "text", "content": "并发回复一。"},
                {"type": "text", "content": "并发回复二。"},
            ])

            def _send(sid: str, grp: str, tag: str) -> dict:
                return runner_mod.post_chat_stream(
                    app,
                    {"sessionId": sid, "content": f"{tag} 北境灯塔并发核验。"},
                    extra_headers={HEADER_W9_EVAL_TOKEN: token, HEADER_W9_EVAL_GROUP: grp},
                )

            with ThreadPoolExecutor(max_workers=2) as pool:
                fut_a = pool.submit(_send, main_sid, "A", "W9_CONC_A")
                fut_c = pool.submit(_send, meta["branch_sid"], "C", "W9_CONC_C")
                res_a = fut_a.result()
                res_c = fut_c.result()

            recs = upstream.snapshot()
            rec_a = next((r for r in recs if "W9_CONC_A" in r.get("text", "")), None)
            rec_c = next((r for r in recs if "W9_CONC_C" in r.get("text", "")), None)
            a_ok = (
                rec_a is not None
                and synth.TAG_OPT_KEYWORD_BEACON in rec_a.get("text", "")
                and len(set(rec_a.get("declared_tools") or []) & RETRIEVAL_TOOLS) == 0
                and res_a["terminal"] == "done"
            )
            c_ok = (
                rec_c is not None
                and synth.TAG_OPT_KEYWORD_BEACON not in rec_c.get("text", "")
                and len(set(rec_c.get("declared_tools") or []) & RETRIEVAL_TOOLS) > 0
                and res_c["terminal"] == "done"
            )
            controls.append({
                "control_id": "w9_3_neg_concurrent_a_c_no_crosstalk",
                "group_a_isolated": a_ok,
                "group_c_isolated": c_ok,
                "status": "pass" if (a_ok and c_ok) else "fail",
            })

    # 5. W9-4 negative control: Group D reverted to legacy W9-3 placeholder cue -> MUST fail.
    if d_sample_bundle and d_sample_report and (d_sample_bundle.get("records") or []):
        mut_d_bundle = copy.deepcopy(d_sample_bundle)
        orig_d_text = str(mut_d_bundle["records"][0].get("text", ""))
        reverted_d_text = _RE_SHORT_CUE_BLOCK.sub(
            f"<recall_short_cue>\n{LEGACY_PLACEHOLDER_SHORT_CUE}\n</recall_short_cue>",
            orig_d_text,
            count=1,
        )
        mut_d_bundle["records"][0]["text"] = reverted_d_text
        mut_d_sem = extract_semantic_snapshot(d_sample_report, mut_d_bundle)
        mut_d_errs = validate_group_invariants("D", {"expects_visible_cue": True}, mut_d_sem)
        ok_legacy = (
            "group_d_reverted_to_legacy_placeholder_cue" in mut_d_errs
            and "group_d_missing_visible_scene_cue" in mut_d_errs
        )
        controls.append({
            "control_id": "w9_4_neg_d_reverted_to_legacy_placeholder",
            "expected_failure": "group_d_reverted_to_legacy_placeholder_cue",
            "observed_failures": mut_d_errs,
            "status": "pass" if ok_legacy else "fail",
        })

    # 6. W9-4 negative control: C/D disconnected from <w9_navigation_guide> -> MUST fail.
    if c_sample_bundle and c_sample_report and (c_sample_bundle.get("records") or []):
        mut_c_bundle = copy.deepcopy(c_sample_bundle)
        orig_c_text = str(mut_c_bundle["records"][0].get("text", ""))
        mut_c_bundle["records"][0]["text"] = _RE_W9_NAV_GUIDE.sub("旧版通用工具说明", orig_c_text)
        mut_c_sem = extract_semantic_snapshot(c_sample_report, mut_c_bundle)
        mut_c_errs = validate_group_invariants("C", {"expects_visible_cue": True}, mut_c_sem)
        ok_nav = "group_c_missing_w9_navigation_guide" in mut_c_errs
        controls.append({
            "control_id": "w9_4_neg_cd_disconnected_navigation",
            "expected_failure": "group_c_missing_w9_navigation_guide",
            "observed_failures": mut_c_errs,
            "status": "pass" if ok_nav else "fail",
        })

    # 7. W9-4 negative control: casual chatter forced to emit a D-cue -> MUST fail.
    if casual_c_sample and casual_d_sample:
        cas_c_rep, cas_c_bundle = casual_c_sample
        cas_d_rep, cas_d_bundle = casual_d_sample
        if (cas_c_bundle.get("records") or []) and (cas_d_bundle.get("records") or []):
            mut_cas_d_bundle = copy.deepcopy(cas_d_bundle)
            forced_cue = '<recall_short_cue>\n<w9_visible_cue source="lore">强塞闲聊提醒</w9_visible_cue>\n</recall_short_cue>'
            mut_rec0 = mut_cas_d_bundle["records"][0]
            mut_rec0["text"] = str(mut_rec0.get("text", "")) + "\n\n" + forced_cue
            if isinstance(mut_rec0.get("request_body"), dict):
                rb = mut_rec0["request_body"]
                if isinstance(rb.get("messages"), list) and rb["messages"]:
                    if rb["messages"][-1].get("role") == "user" and isinstance(rb["messages"][-1].get("content"), list):
                        rb["messages"][-1]["content"].append({"type": "text", "text": "\n\n" + forced_cue})
                    else:
                        rb["messages"].insert(max(1, len(rb["messages"]) - 1), {"role": "system", "content": forced_cue})
            sem_cas_c = extract_semantic_snapshot(cas_c_rep, cas_c_bundle)
            sem_cas_d = extract_semantic_snapshot(cas_d_rep, mut_cas_d_bundle)
            cas_d_errs = validate_group_invariants("D", {"expects_visible_cue": False, "expect_zero_tools": True}, sem_cas_d)
            cas_c_rec0 = cas_c_bundle["records"][0]
            cas_diffs = compare_group_semantics(
                {"C": sem_cas_c, "D": sem_cas_d},
                expects_visible_cue=False,
                first_packets={
                    "C": cas_c_rec0 if isinstance(cas_c_rec0.get("request_body"), dict) else str(cas_c_rec0.get("text", "")),
                    "D": mut_rec0 if isinstance(mut_rec0.get("request_body"), dict) else str(mut_rec0.get("text", "")),
                },
            )
            ok_casual_forced = (
                "group_d_unexpected_cue_in_casual_or_noclue" in cas_d_errs
                and not cas_diffs["C_vs_D"]["single_variable_short_cue_only"]
            )
            controls.append({
                "control_id": "w9_4_neg_casual_chatter_forced_cue",
                "expected_failure": "group_d_unexpected_cue_in_casual_or_noclue",
                "observed_failures": cas_d_errs,
                "cd_contract_ok": cas_diffs["C_vs_D"]["single_variable_short_cue_only"],
                "status": "pass" if ok_casual_forced else "fail",
            })

    return controls


def run_eval_disabled_equivalence(
    *,
    runner_mod,
    normal_binary: Path,
    eval_binary: Path,
    baseline_root: Path,
    meta: dict,
    path_mode: str,
    runtime: Path | None,
) -> dict:
    """Verify default-behavior equivalence: normal build == normal+forged == w9eval-disabled+forged == Group B."""
    spec = next(s for s in build_seven_category_case_specs(meta) if s["case_id"] == "cat5_old_fact_and_correction")
    token = secrets.token_hex(16)
    forged_headers = {
        HEADER_W9_EVAL_TOKEN: "forged-token-0123456789abcdef",
        HEADER_W9_EVAL_GROUP: "A",
        "X-Pi-Tavern-W9-Eval-Controls": '{"disableRetrievalTools":true,"disableMemoryPrefetch":true}',
    }
    forged_payload = {
        "w9EvalGroup": "A",
        "experimentGroup": "C",
        "disableRetrievalTools": True,
    }

    runs: dict[str, dict] = {}
    with runner_mod.mock_upstream() as upstream:
        variants = [
            ("normal_binary_clean", normal_binary, None, None, None),
            ("normal_binary_forged", normal_binary, None, forged_headers, forged_payload),
            ("w9eval_disabled_forged", eval_binary, None, forged_headers, forged_payload),
            ("w9eval_group_b", eval_binary, {ENV_W9_EVAL_TOKEN: token}, {HEADER_W9_EVAL_TOKEN: token, HEADER_W9_EVAL_GROUP: "B"}, None),
        ]
        for label, bin_path, env_extra, hdr_extra, pay_extra in variants:
            rep, bundle = runner_mod.run_isolated_case(
                binary=bin_path,
                baseline_root=baseline_root,
                runtime=runtime,
                mode=path_mode,
                upstream=upstream,
                case_id=f"equiv_{label}",
                category="default_equivalence",
                session_id=spec["session_id"],
                user_prompt=spec["user_prompt"],
                script=spec["script"],
                expected_evidence_ids=spec["expected_evidence_ids"],
                forbidden_sentinels=spec["forbidden_sentinels"],
                deferred_titles=spec["deferred_titles"],
                estimated_material_tokens=spec["estimated_material_tokens"],
                allow_first_packet_evidence=True,
                required_tool_steps=spec["required_tool_steps"],
                extra_env=env_extra,
                extra_headers=hdr_extra,
                extra_payload=pay_extra,
            )
            sem = extract_semantic_snapshot(rep, bundle)
            sem.pop("case_id", None)
            runs[label] = {"status": rep["status"], "semantic": sem}

        # Non-vacuity control: valid token + Group A on w9eval binary MUST differ from normal_binary_clean.
        rep_a, bundle_a = runner_mod.run_isolated_case(
            binary=eval_binary,
            baseline_root=baseline_root,
            runtime=runtime,
            mode=path_mode,
            upstream=upstream,
            case_id="equiv_control_w9eval_group_a",
            category="default_equivalence_control",
            session_id=spec["session_id"],
            user_prompt=spec["user_prompt"],
            script=spec["group_a_script"],
            expected_evidence_ids=[],
            forbidden_sentinels=spec["forbidden_sentinels"],
            deferred_titles=spec["deferred_titles"],
            estimated_material_tokens=spec["estimated_material_tokens"],
            expect_zero_tools=True,
            extra_env={ENV_W9_EVAL_TOKEN: token},
            extra_headers={HEADER_W9_EVAL_TOKEN: token, HEADER_W9_EVAL_GROUP: "A"},
        )
        sem_a = extract_semantic_snapshot(rep_a, bundle_a)
        sem_a.pop("case_id", None)

    baseline_sem = runs["normal_binary_clean"]["semantic"]
    equiv_checks = {
        "normal_clean_eq_normal_forged": baseline_sem == runs["normal_binary_forged"]["semantic"],
        "normal_clean_eq_w9eval_disabled_forged": baseline_sem == runs["w9eval_disabled_forged"]["semantic"],
        "normal_clean_eq_w9eval_group_b": baseline_sem == runs["w9eval_group_b"]["semantic"],
        "w9eval_group_a_differs_from_normal": (
            baseline_sem != sem_a
            and len(sem_a["retrieval_tools_declared"]) == 0
            and not sem_a["has_long_term_memories_block"]
        ),
    }
    all_ok = (
        all(r["status"] == "pass" for r in runs.values())
        and rep_a["status"] == "pass"
        and all(equiv_checks.values())
    )
    return {
        "path": path_mode,
        "status": "pass" if all_ok else "fail",
        "equivalence_checks": equiv_checks,
        "variants": runs,
        "active_control_group_a": {"status": rep_a["status"], "semantic": sem_a},
    }
