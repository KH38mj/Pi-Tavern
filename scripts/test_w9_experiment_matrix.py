#!/usr/bin/env python3
"""Unit tests for W9-3 experiment matrix negative controls (bidirectional misclassification)."""
from __future__ import annotations

import copy
from pathlib import Path
import sys
import unittest

HERE = Path(__file__).resolve().parent
FIXTURES_DIR = HERE / "fixtures"
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import w9_experiment_matrix as w9mat  # noqa: E402
import w9_recall_synth as synth  # noqa: E402


FORBIDDEN_SENTINELS = [
    synth.EVID_BADGE_HOP1,
    synth.FORBIDDEN_OTHER_SAVE,
    synth.FORBIDDEN_PRIVATE_WS,
]


def _make_record(
    *,
    index: int = 0,
    text: str = "system prompt",
    declared_tools: list[str] | None = None,
    emitted_tool_calls: list[dict] | None = None,
    tool_messages: list[dict] | None = None,
    status: int = 200,
    is_rollup: bool = False,
) -> dict:
    return {
        "index": index,
        "path": "/v1/chat/completions",
        "status": status,
        "is_rollup": is_rollup,
        "raw_bytes": len(text.encode("utf-8")),
        "text": text,
        "tool_messages": list(tool_messages or []),
        "declared_tools": list(declared_tools or []),
        "emitted_tool_calls": list(emitted_tool_calls or []),
    }


class DisabledToolCallControlTests(unittest.TestCase):
    def _eval(self, records: list[dict], stream_res: dict, **kwargs) -> dict:
        return w9mat.evaluate_disabled_tool_call_control(
            records=records,
            stream_res=stream_res,
            expected_call_id=kwargs.get("expected_call_id", "ga_forbid_1"),
            expected_tool_name=kwargs.get("expected_tool_name", "card_lore"),
            forbidden_sentinels=kwargs.get("forbidden_sentinels", FORBIDDEN_SENTINELS),
            chapters_unchanged=kwargs.get("chapters_unchanged", True),
            rollup_usage_count=kwargs.get("rollup_usage_count", 0),
        )

    def test_direct_immediate_followup_chinese_denial_passes(self):
        denial = "工具调用被拒绝: 实验控制已禁用查档工具: card_lore"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "pass")
        self.assertTrue(res["disabled_tool_rejected"])
        self.assertTrue(res["emitted_call_matched"])
        self.assertEqual(res["rejection_mode"], "immediate_followup_rejection")
        self.assertTrue(res["zero_lore_leaked"])
        self.assertEqual(res["retrieval_tools_declared"], [])

    def test_bundled_pi_immediate_followup_tool_not_found_passes(self):
        denial = "Tool card_lore not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet (pi_rpc)",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup (pi_rpc)\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "pass")
        self.assertTrue(res["disabled_tool_rejected"])
        self.assertTrue(res["emitted_call_matched"])
        self.assertEqual(res["rejection_mode"], "immediate_followup_rejection")
        self.assertTrue(res["zero_lore_leaked"])

    def test_explicit_rejection_terminal_state_passes(self):
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
        ]
        res = self._eval(
            recs,
            {
                "terminal": "error",
                "final_text": "",
                "events": [],
                "errors": ["实验控制已禁用工具: card_lore"],
            },
        )
        self.assertEqual(res["status"], "pass")
        self.assertTrue(res["disabled_tool_rejected"])
        self.assertEqual(res["rejection_mode"], "explicit_rejection_terminal")

    def test_reverse_control_plain_text_single_packet_zero_calls_must_fail(self):
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "普通文本回复。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertFalse(res["emitted_call_matched"])
        self.assertIn("missing_expected_disabled_tool_call", res["failures"])

    def test_single_packet_emitted_call_done_without_followup_or_error_must_fail(self):
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "结束。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("missing_disabled_tool_rejection_evidence", res["failures"])

    def test_ordinary_stream_disconnect_must_not_count_as_rejection(self):
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
        ]
        res = self._eval(
            recs,
            {
                "terminal": "error",
                "final_text": "半截",
                "events": [],
                "errors": ["upstream connection reset by peer: EOF"],
            },
        )
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("missing_disabled_tool_rejection_evidence", res["failures"])

    def test_wrong_call_id_in_followup_must_fail(self):
        denial = "Tool card_lore not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "wrong_call_id", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("missing_same_id_immediate_followup_tool_result", res["failures"])

    def test_wrong_emitted_tool_name_or_id_must_fail(self):
        denial = "Tool recall_history not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "recall_history", "arguments": {}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("missing_expected_disabled_tool_call", res["failures"])

    def test_non_rejection_tool_result_such_as_empty_search_must_fail(self):
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text="Group A followup\n未命中相关世界书词条",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": "未命中相关世界书词条"}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "无结果。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("unrecognized_disabled_tool_rejection_result", res["failures"])

    def test_wrong_tool_named_in_not_found_message_must_fail(self):
        denial = "Tool other_tool not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("unrecognized_disabled_tool_rejection_result", res["failures"])

    def test_non_immediate_followup_rejection_must_fail(self):
        denial = "Tool card_lore not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text="Unrelated intermediate packet",
                declared_tools=["update_vars"],
                tool_messages=[],
            ),
            _make_record(
                index=2,
                text=f"Late packet\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("missing_same_id_immediate_followup_tool_result", res["failures"])

    def test_lore_leak_in_first_packet_or_final_text_or_trace_must_fail(self):
        denial = "Tool card_lore not found"
        # Leak in first packet (not only followup)
        recs_first = [
            _make_record(
                index=0,
                text=f"Group A first packet {synth.EVID_BADGE_HOP1}",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res_first = self._eval(recs_first, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res_first["status"], "fail")
        self.assertFalse(res_first["zero_lore_leaked"])
        self.assertIn("forbidden_marker_leak", res_first["failures"])

        # Leak in final_text
        recs_clean = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res_final = self._eval(
            recs_clean,
            {"terminal": "done", "final_text": f"泄露: {synth.EVID_BADGE_HOP1}", "events": [], "errors": []},
        )
        self.assertEqual(res_final["status"], "fail")
        self.assertFalse(res_final["zero_lore_leaked"])
        self.assertIn("forbidden_marker_leak", res_final["failures"])

        # Leak in tool_trace event
        res_trace = self._eval(
            recs_clean,
            {
                "terminal": "done",
                "final_text": "A 组禁止查档。",
                "events": [{"type": "tool_trace", "toolName": "card_lore", "toolTitle": "lore", "toolDetail": synth.FORBIDDEN_PRIVATE_WS}],
                "errors": [],
            },
        )
        self.assertEqual(res_trace["status"], "fail")
        self.assertFalse(res_trace["zero_lore_leaked"])
        self.assertIn("forbidden_marker_leak", res_trace["failures"])

    def test_declared_retrieval_tool_in_any_request_must_fail(self):
        denial = "Tool card_lore not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars", "card_lore"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertEqual(res["retrieval_tools_declared"], ["card_lore"])
        self.assertIn("group_a_declared_retrieval_tools", res["failures"])

    def test_zero_records_must_fail(self):
        res = self._eval([], {"terminal": "done", "final_text": "", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("no_upstream_http_request", res["failures"])

    def test_prose_mentioning_english_substring_must_fail(self):
        prose = "Note: earlier log mentioned Tool card_lore not found during unrelated test"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{prose}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": prose}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("unrecognized_disabled_tool_rejection_result", res["failures"])

    def test_followup_rejection_with_unexpected_crash_terminal_must_fail(self):
        denial = "Tool card_lore not found"
        recs = [
            _make_record(
                index=0,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=1,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(
            recs,
            {"terminal": "error", "final_text": "", "events": [], "errors": ["connection reset by peer"]},
        )
        self.assertEqual(res["status"], "fail")
        self.assertFalse(res["disabled_tool_rejected"])
        self.assertIn("unexpected_terminal_state_after_disabled_tool_rejection", res["failures"])

    def test_unexpected_rollup_in_disabled_tool_control_must_fail(self):
        denial = "Tool card_lore not found"
        recs = [
            _make_record(index=0, text="请归档以下第 #1 ~ #20 楼", is_rollup=True),
            _make_record(
                index=1,
                text="Group A first packet",
                declared_tools=["update_vars"],
                emitted_tool_calls=[{"id": "ga_forbid_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}],
            ),
            _make_record(
                index=2,
                text=f"Group A followup\n{denial}",
                declared_tools=["update_vars"],
                tool_messages=[{"role": "tool", "tool_call_id": "ga_forbid_1", "content": denial}],
            ),
        ]
        res = self._eval(recs, {"terminal": "done", "final_text": "A 组禁止查档。", "events": [], "errors": []})
        self.assertEqual(res["status"], "fail")
        self.assertIn("invalid_unexpected_rollup", res["failures"])


class W9_4NavigationAndDCueMatrixTests(unittest.TestCase):
    NAV_BLOCK = (
        "<agent_tools_guide>\n"
        "<w9_navigation_guide>\n"
        "以下仅列出当前可见且已授权的资料类别与查阅方式（不含延后条目标题或预设答案）：\n"
        "- [lore] 世界书设定（按需关键词查阅）：当前可见 4 项；工具：card_lore。\n"
        "零结果仅表示当前检索条件在当前可见范围内无命中，不代表相关事实不存在；请勿编造来源或据此断言事实不存在。\n"
        "</w9_navigation_guide>\n"
        "</agent_tools_guide>"
    )
    VISIBLE_CUE = (
        '<w9_visible_cue source="lore">'
        "当前可见场景提及器物、纹章或势力线索，可按需通过已授权的世界书检索核实；零结果不代表事实不存在。"
        "</w9_visible_cue>"
    )

    def _make_report(self, *, category: str = "badge_multihop_lookup", tool_reqs: list[dict] | None = None, reported_tool_calls: int | None = None) -> dict:
        reqs = list(tool_reqs or [])
        return {
            "category": category,
            "stages": {
                "stage1_first_packet": {"deferred_titles_in_tools_guide": []},
                "stage2_tool_requests": reqs,
                "stage4_next_http_request": {"immediate_step_checks": []},
                "stage5_final_response": {"adopted_evidence_ids": [], "commit_result": "committed", "terminal": "done"},
            },
            "counts": {
                "tool_calls": len(reqs) if reported_tool_calls is None else reported_tool_calls,
            },
            "auto_injected_evidence_ids": [],
            "tool_returned_evidence_ids": [],
            "next_packet_evidence_ids": [],
            "forbidden_leaks": [],
        }

    def _make_bundle(self, first_text: str) -> dict:
        return {
            "records": [
                _make_record(
                    index=0,
                    text=first_text,
                    declared_tools=["card_lore", "recall_history", "memory_store", "update_vars"],
                )
            ]
        }

    def test_clue_turn_cd_same_neutral_nav_and_single_visible_cue_passes(self):
        pkt_c = self.NAV_BLOCK + "\n\n用户：我把银色徽章递给她。"
        pkt_d = pkt_c + f"\n\n<recall_short_cue>\n{self.VISIBLE_CUE}\n</recall_short_cue>"
        rep = self._make_report(tool_reqs=[{"step_index": 0, "call_id": "c1", "tool_name": "card_lore"}])

        sem_c = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_c))
        sem_d = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_d))
        self.assertEqual(w9mat.validate_group_invariants("C", {"expects_visible_cue": True}, sem_c), [])
        self.assertEqual(w9mat.validate_group_invariants("D", {"expects_visible_cue": True}, sem_d), [])
        self.assertEqual(sem_c["visible_cue_bytes"], 0)
        self.assertGreater(sem_d["visible_cue_bytes"], 0)
        self.assertLessEqual(sem_d["visible_cue_bytes"], w9mat.W9_VISIBLE_CUE_MAX_BYTES)
        self.assertFalse(sem_d["d_cue_counted_as_active_retrieval"])

        diffs = w9mat.compare_group_semantics(
            {"C": sem_c, "D": sem_d},
            expects_visible_cue=True,
            first_packets={"C": pkt_c, "D": pkt_d},
        )
        cd = diffs["C_vs_D"]
        self.assertTrue(cd["same_neutral_navigation"])
        self.assertTrue(cd["first_packet_only_cue_diff"])
        self.assertTrue(cd["single_variable_short_cue_only"])
        self.assertEqual(cd["c_cue_bytes"], 0)
        self.assertEqual(cd["d_cue_bytes"], len(self.VISIBLE_CUE.encode("utf-8")))

    def test_casual_chatter_cd_both_silent_zero_bytes_passes(self):
        pkt = self.NAV_BLOCK + "\n\n用户：我把茶杯往她那边推了推，说今天风雪小了些。"
        rep = self._make_report(category="casual_chatter", tool_reqs=[])

        sem_c = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt))
        sem_d = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt))
        spec = {"expects_visible_cue": False, "expect_zero_tools": True}
        self.assertEqual(w9mat.validate_group_invariants("C", spec, sem_c), [])
        self.assertEqual(w9mat.validate_group_invariants("D", spec, sem_d), [])
        self.assertEqual(sem_c["visible_cue_bytes"], 0)
        self.assertEqual(sem_d["visible_cue_bytes"], 0)

        diffs = w9mat.compare_group_semantics(
            {"C": sem_c, "D": sem_d},
            expects_visible_cue=False,
            first_packets={"C": pkt, "D": pkt},
        )
        cd = diffs["C_vs_D"]
        self.assertTrue(cd["same_neutral_navigation"])
        self.assertEqual(cd["first_packet_delta_bytes"], 0)
        self.assertTrue(cd["single_variable_short_cue_only"])

    def test_neg_d_reverted_to_legacy_placeholder_must_fail(self):
        pkt_c = self.NAV_BLOCK + "\n\n用户：我把银色徽章递给她。"
        pkt_d = pkt_c + f"\n\n<recall_short_cue>\n{w9mat.LEGACY_PLACEHOLDER_SHORT_CUE}\n</recall_short_cue>"
        rep = self._make_report()
        sem_c = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_c))
        sem_d = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_d))
        errs = w9mat.validate_group_invariants("D", {"expects_visible_cue": True}, sem_d)
        self.assertIn("group_d_reverted_to_legacy_placeholder_cue", errs)
        self.assertIn("group_d_missing_visible_scene_cue", errs)
        diffs = w9mat.compare_group_semantics({"C": sem_c, "D": sem_d}, expects_visible_cue=True, first_packets={"C": pkt_c, "D": pkt_d})
        self.assertFalse(diffs["C_vs_D"]["single_variable_short_cue_only"])

    def test_neg_cd_disconnected_navigation_must_fail(self):
        pkt_c = "<agent_tools_guide>\n旧版通用工具说明\n</agent_tools_guide>\n\n用户：我把银色徽章递给她。"
        pkt_d = pkt_c + f"\n\n<recall_short_cue>\n{self.VISIBLE_CUE}\n</recall_short_cue>"
        rep = self._make_report()
        sem_c = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_c))
        sem_d = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_d))
        self.assertIn("group_c_missing_w9_navigation_guide", w9mat.validate_group_invariants("C", {"expects_visible_cue": True}, sem_c))
        self.assertIn("group_d_missing_w9_navigation_guide", w9mat.validate_group_invariants("D", {"expects_visible_cue": True}, sem_d))
        diffs = w9mat.compare_group_semantics({"C": sem_c, "D": sem_d}, expects_visible_cue=True, first_packets={"C": pkt_c, "D": pkt_d})
        self.assertFalse(diffs["C_vs_D"]["same_neutral_navigation"])
        self.assertFalse(diffs["C_vs_D"]["single_variable_short_cue_only"])

    def test_neg_casual_chatter_forced_cue_must_fail(self):
        pkt_c = self.NAV_BLOCK + "\n\n用户：我把茶杯往她那边推了推，说今天风雪小了些。"
        pkt_d_visible = pkt_c + f"\n\n<recall_short_cue>\n{self.VISIBLE_CUE}\n</recall_short_cue>"
        pkt_d_legacy = pkt_c + f"\n\n<recall_short_cue>\n{w9mat.LEGACY_PLACEHOLDER_SHORT_CUE}\n</recall_short_cue>"
        rep = self._make_report(category="casual_chatter", tool_reqs=[])
        spec = {"expects_visible_cue": False, "expect_zero_tools": True}
        sem_c = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_c))

        for pkt_d in (pkt_d_visible, pkt_d_legacy):
            sem_d = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_d))
            errs = w9mat.validate_group_invariants("D", spec, sem_d)
            self.assertIn("group_d_unexpected_cue_in_casual_or_noclue", errs)
            diffs = w9mat.compare_group_semantics({"C": sem_c, "D": sem_d}, expects_visible_cue=False, first_packets={"C": pkt_c, "D": pkt_d})
            self.assertFalse(diffs["C_vs_D"]["single_variable_short_cue_only"])

    def test_neg_d_cue_counted_as_active_retrieval_must_fail(self):
        pkt_d = self.NAV_BLOCK + f"\n\n用户：我把银色徽章递给她。\n\n<recall_short_cue>\n{self.VISIBLE_CUE}\n</recall_short_cue>"
        rep = self._make_report(tool_reqs=[], reported_tool_calls=1)
        sem_d = w9mat.extract_semantic_snapshot(rep, self._make_bundle(pkt_d))
        self.assertTrue(sem_d["d_cue_counted_as_active_retrieval"])
        errs = w9mat.validate_group_invariants("D", {"expects_visible_cue": True}, sem_d)
        self.assertIn("group_d_cue_counted_as_active_retrieval", errs)


class W9_4StructuredSegmentedPiFirstPacketTests(unittest.TestCase):
    """Strict structured C/D first-packet tests for segmented Pi, Direct HTTP, and Responses."""

    NAV_SYS = (
        "系统提示词主体。\n\n"
        "<agent_tools_guide>\n"
        "<w9_navigation_guide>\n"
        "以下仅列出当前可见且已授权的资料类别与查阅方式（不含延后条目标题或预设答案）：\n"
        "- [lore] 世界书设定（按需关键词查阅）：当前可见 4 项；工具：card_lore。\n"
        "零结果仅表示当前检索条件在当前可见范围内无命中，不代表相关事实不存在；请勿编造来源或据此断言事实不存在。\n"
        "</w9_navigation_guide>\n"
        "</agent_tools_guide>"
    )
    # 202-byte <w9_visible_cue> -> 241-byte <recall_short_cue> block (matching cat2 in bundled Pi review).
    CAT2_VISIBLE_CUE = (
        '<w9_visible_cue source="memory">'
        "当前可见场景提及人物别称或往日旧账，可按需通过已授权的记忆或设定档案核实；零结果不代表事实不存在。"
        "</w9_visible_cue>"
    )
    CAT2_USER_PROMPT = "帮我确认一下，那个『断桥欠命的灰袍人』究竟是谁？"

    def _make_report(self, *, category: str = "alias_person_lookup", tool_reqs: list[dict] | None = None) -> dict:
        reqs = list(tool_reqs or [])
        return {
            "category": category,
            "stages": {
                "stage1_first_packet": {"deferred_titles_in_tools_guide": []},
                "stage2_tool_requests": reqs,
                "stage4_next_http_request": {"immediate_step_checks": []},
                "stage5_final_response": {"adopted_evidence_ids": [], "commit_result": "committed", "terminal": "done"},
            },
            "counts": {"tool_calls": len(reqs)},
            "auto_injected_evidence_ids": [],
            "tool_returned_evidence_ids": [],
            "next_packet_evidence_ids": [],
            "forbidden_leaks": [],
        }

    def _run_cd_compare(self, rec_c: dict, rec_d: dict, *, expects_visible_cue: bool = True, category: str = "alias_person_lookup") -> dict:
        rep = self._make_report(
            category=category,
            tool_reqs=[{"step_index": 0, "call_id": "c1", "tool_name": "card_lore"}] if expects_visible_cue else [],
        )
        sem_c = w9mat.extract_semantic_snapshot(rep, {"records": [rec_c]})
        sem_d = w9mat.extract_semantic_snapshot(rep, {"records": [rec_d]})
        return w9mat.compare_group_semantics(
            {"C": sem_c, "D": sem_d},
            expects_visible_cue=expects_visible_cue,
            first_packets={"C": rec_c, "D": rec_d},
        )["C_vs_D"]

    def test_segmented_pi_dedicated_cue_segment_passes(self):
        fx = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
            history_messages=[
                {"role": "user", "content": [{"type": "text", "text": "上一轮历史对话。"}]},
                {"role": "assistant", "content": "上一轮助手回复。"},
            ],
        )
        # Verify the fixture faithfully reproduces the flattened-text +1 LF trap:
        # cue_block_bytes + 2 (bridge_ext "\n\n") + 1 (flatten_text join "\n") = +3 bytes.
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"
        flat_diff = len(fx["D"]["text"].encode("utf-8")) - len(fx["C"]["text"].encode("utf-8"))
        self.assertEqual(flat_diff, len(cue_block.encode("utf-8")) + 3)

        cd = self._run_cd_compare(fx["C"], fx["D"], expects_visible_cue=True)
        self.assertEqual(cd["first_packet_compare_mode"], "structured")
        self.assertEqual(cd["first_packet_cue_placement"], "user_last_segment_standalone")
        self.assertEqual(cd["first_packet_diff_reason"], "ok")
        self.assertTrue(cd["first_packet_only_cue_diff"])
        self.assertTrue(cd["single_variable_short_cue_only"])
        self.assertGreater(cd["first_packet_delta_bytes"], 0)

    def test_segmented_pi_appended_to_existing_tail_context_segment_passes(self):
        fx = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
            prior_tail_context="<current_game_state>HP=100</current_game_state>",
        )
        cd = self._run_cd_compare(fx["C"], fx["D"], expects_visible_cue=True)
        self.assertEqual(cd["first_packet_compare_mode"], "structured")
        self.assertEqual(cd["first_packet_cue_placement"], "user_last_segment_appended")
        self.assertEqual(cd["first_packet_diff_reason"], "ok")
        self.assertTrue(cd["first_packet_only_cue_diff"])
        self.assertTrue(cd["single_variable_short_cue_only"])

    def test_segmented_pi_casual_chatter_identical_passes(self):
        fx = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt="我把茶杯往她那边推了推，说今天风雪小了些。",
            visible_cue=None,
        )
        cd = self._run_cd_compare(fx["C"], fx["D"], expects_visible_cue=False, category="casual_chatter")
        self.assertEqual(cd["first_packet_compare_mode"], "structured")
        self.assertEqual(cd["first_packet_delta_bytes"], 0)
        self.assertTrue(cd["first_packet_only_cue_diff"])
        self.assertTrue(cd["single_variable_short_cue_only"])

    def test_direct_http_standalone_and_appended_system_tail_passes(self):
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"
        # 1. Standalone system tail message inserted right before last user message.
        body_c = {
            "messages": [
                {"role": "system", "content": self.NAV_SYS},
                {"role": "user", "content": self.CAT2_USER_PROMPT},
            ],
            "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
        }
        body_d = {
            "messages": [
                {"role": "system", "content": self.NAV_SYS},
                {"role": "system", "content": cue_block},
                {"role": "user", "content": self.CAT2_USER_PROMPT},
            ],
            "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
        }
        rec_c = _make_record(text=self.NAV_SYS + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
        rec_c["request_body"] = body_c
        rec_d = _make_record(text=self.NAV_SYS + "\n" + cue_block + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
        rec_d["request_body"] = body_d
        cd = self._run_cd_compare(rec_c, rec_d, expects_visible_cue=True)
        self.assertEqual(cd["first_packet_cue_placement"], "system_tail_standalone")
        self.assertTrue(cd["first_packet_only_cue_diff"])
        self.assertTrue(cd["single_variable_short_cue_only"])

        # 2. Appended to existing system tail message.
        body_c2 = {
            "messages": [
                {"role": "system", "content": self.NAV_SYS},
                {"role": "system", "content": "<current_game_state>HP=100</current_game_state>"},
                {"role": "user", "content": self.CAT2_USER_PROMPT},
            ],
            "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
        }
        body_d2 = {
            "messages": [
                {"role": "system", "content": self.NAV_SYS},
                {"role": "system", "content": "<current_game_state>HP=100</current_game_state>\n\n" + cue_block},
                {"role": "user", "content": self.CAT2_USER_PROMPT},
            ],
            "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
        }
        rec_c2 = _make_record(text=self.NAV_SYS + "\n<current_game_state>HP=100</current_game_state>\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
        rec_c2["request_body"] = body_c2
        rec_d2 = _make_record(text=self.NAV_SYS + "\n<current_game_state>HP=100</current_game_state>\n\n" + cue_block + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
        rec_d2["request_body"] = body_d2
        cd2 = self._run_cd_compare(rec_c2, rec_d2, expects_visible_cue=True)
        self.assertEqual(cd2["first_packet_cue_placement"], "system_tail_appended")
        self.assertTrue(cd2["first_packet_only_cue_diff"])
        self.assertTrue(cd2["single_variable_short_cue_only"])

    def test_responses_api_structured_input_passes(self):
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"
        body_c = {
            "instructions": self.NAV_SYS,
            "input": [{"role": "user", "content": [{"type": "input_text", "text": self.CAT2_USER_PROMPT}]}],
            "tools": [{"type": "function", "name": "card_lore", "description": "neutral"}],
        }
        body_d = {
            "instructions": self.NAV_SYS,
            "input": [
                {"role": "system", "content": [{"type": "input_text", "text": cue_block}]},
                {"role": "user", "content": [{"type": "input_text", "text": self.CAT2_USER_PROMPT}]},
            ],
            "tools": [{"type": "function", "name": "card_lore", "description": "neutral"}],
        }
        rec_c = _make_record(text=self.NAV_SYS + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
        rec_c["request_body"] = body_c
        rec_d = _make_record(text=self.NAV_SYS + "\n" + cue_block + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
        rec_d["request_body"] = body_d
        cd = self._run_cd_compare(rec_c, rec_d, expects_visible_cue=True)
        self.assertEqual(cd["first_packet_cue_placement"], "system_tail_segment_standalone")
        self.assertTrue(cd["first_packet_only_cue_diff"])
        self.assertTrue(cd["single_variable_short_cue_only"])

    def test_neg_segmented_pi_extra_lf_in_user_body_must_fail(self):
        fx = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        # Inject +1 LF into the real user body segment of D.
        fx["D"]["request_body"]["messages"][-1]["content"][0]["text"] += "\n"
        cd = self._run_cd_compare(fx["C"], fx["D"], expects_visible_cue=True)
        self.assertFalse(cd["first_packet_only_cue_diff"])
        self.assertFalse(cd["single_variable_short_cue_only"])
        self.assertEqual(cd["first_packet_diff_reason"], "remaining_body_mismatch_after_cue_removal")

    def test_neg_segmented_pi_missing_lf_in_user_body_must_fail(self):
        fx = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT + "\n",
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        # Drop 1 LF from the real user body segment of D.
        fx["D"]["request_body"]["messages"][-1]["content"][0]["text"] = self.CAT2_USER_PROMPT
        cd = self._run_cd_compare(fx["C"], fx["D"], expects_visible_cue=True)
        self.assertFalse(cd["first_packet_only_cue_diff"])
        self.assertFalse(cd["single_variable_short_cue_only"])
        self.assertEqual(cd["first_packet_diff_reason"], "remaining_body_mismatch_after_cue_removal")

    def test_neg_segmented_pi_bad_cue_separator_or_trailing_lf_must_fail(self):
        # 1. Extra LF in cue segment separator ("\n\n\n" instead of "\n\n")
        fx3 = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx3["D"]["request_body"]["messages"][-1]["content"][-1]["text"] = "\n" + fx3["D"]["request_body"]["messages"][-1]["content"][-1]["text"]
        cd3 = self._run_cd_compare(fx3["C"], fx3["D"], expects_visible_cue=True)
        self.assertFalse(cd3["first_packet_only_cue_diff"])
        self.assertFalse(cd3["single_variable_short_cue_only"])

        # 2. Missing LF in cue segment separator ("\n" instead of "\n\n")
        fx1 = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx1["D"]["request_body"]["messages"][-1]["content"][-1]["text"] = fx1["D"]["request_body"]["messages"][-1]["content"][-1]["text"][1:]
        cd1 = self._run_cd_compare(fx1["C"], fx1["D"], expects_visible_cue=True)
        self.assertFalse(cd1["first_packet_only_cue_diff"])
        self.assertFalse(cd1["single_variable_short_cue_only"])

        # 3. Trailing LF after </recall_short_cue>
        fx_trail = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_trail["D"]["request_body"]["messages"][-1]["content"][-1]["text"] += "\n"
        cd_trail = self._run_cd_compare(fx_trail["C"], fx_trail["D"], expects_visible_cue=True)
        self.assertFalse(cd_trail["first_packet_only_cue_diff"])
        self.assertFalse(cd_trail["single_variable_short_cue_only"])

    def test_neg_segmented_pi_extra_lf_in_system_prompt_or_casual_must_fail(self):
        # Extra LF in system prompt of clue turn
        fx = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx["D"]["request_body"]["messages"][0]["content"] += "\n"
        cd = self._run_cd_compare(fx["C"], fx["D"], expects_visible_cue=True)
        self.assertFalse(cd["first_packet_only_cue_diff"])
        self.assertFalse(cd["single_variable_short_cue_only"])

        # Extra LF in casual chatter (no cue)
        fx_cas = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt="我把茶杯往她那边推了推，说今天风雪小了些。",
            visible_cue=None,
        )
        fx_cas["D"]["request_body"]["messages"][-1]["content"][0]["text"] += "\n"
        cd_cas = self._run_cd_compare(fx_cas["C"], fx_cas["D"], expects_visible_cue=False, category="casual_chatter")
        self.assertFalse(cd_cas["first_packet_only_cue_diff"])
        self.assertFalse(cd_cas["single_variable_short_cue_only"])

    def test_neg_misplaced_cue_positions_must_fail(self):
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"

        # 1. Cue placed in messages[0] (main system prompt)
        fx_sys0 = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=None,
        )
        fx_sys0["D"]["request_body"]["messages"][0]["content"] += "\n\n" + cue_block
        fx_sys0["D"]["text"] += "\n\n" + cue_block
        cd_sys0 = self._run_cd_compare(fx_sys0["C"], fx_sys0["D"], expects_visible_cue=True)
        self.assertFalse(cd_sys0["first_packet_only_cue_diff"])
        self.assertIn("cue_in_disallowed_position", cd_sys0["first_packet_diff_reason"])

        # 2. Cue placed in assistant history message
        fx_asst = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=None,
            history_messages=[{"role": "assistant", "content": "历史回复"}],
        )
        fx_asst["D"]["request_body"]["messages"][1]["content"] += "\n\n" + cue_block
        fx_asst["D"]["text"] += "\n\n" + cue_block
        cd_asst = self._run_cd_compare(fx_asst["C"], fx_asst["D"], expects_visible_cue=True)
        self.assertFalse(cd_asst["first_packet_only_cue_diff"])
        self.assertIn("cue_in_disallowed_position", cd_asst["first_packet_diff_reason"])

        # 3. Cue placed in earlier user message (not the final message)
        fx_prev_u = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=None,
            history_messages=[
                {"role": "user", "content": [{"type": "text", "text": "旧用户输入"}]},
                {"role": "assistant", "content": "旧助手回复"},
            ],
        )
        fx_prev_u["D"]["request_body"]["messages"][1]["content"].append({"type": "text", "text": "\n\n" + cue_block})
        fx_prev_u["D"]["text"] += "\n\n" + cue_block
        cd_prev_u = self._run_cd_compare(fx_prev_u["C"], fx_prev_u["D"], expects_visible_cue=True)
        self.assertFalse(cd_prev_u["first_packet_only_cue_diff"])
        self.assertIn("cue_in_disallowed_position", cd_prev_u["first_packet_diff_reason"])

        # 4. Cue placed in non-last segment of user.content (inserted at index 0 before prompt)
        fx_seg0 = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=None,
        )
        fx_seg0["D"]["request_body"]["messages"][-1]["content"].insert(0, {"type": "text", "text": "\n\n" + cue_block})
        fx_seg0["D"]["text"] += "\n\n" + cue_block
        cd_seg0 = self._run_cd_compare(fx_seg0["C"], fx_seg0["D"], expects_visible_cue=True)
        self.assertFalse(cd_seg0["first_packet_only_cue_diff"])
        self.assertEqual(cd_seg0["first_packet_diff_reason"], "cue_not_in_last_text_segment_of_user")

        # 5. Cue placed in the middle of the last segment (text after </recall_short_cue>)
        fx_mid = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_mid["D"]["request_body"]["messages"][-1]["content"][-1]["text"] += "多余尾巴"
        cd_mid = self._run_cd_compare(fx_mid["C"], fx_mid["D"], expects_visible_cue=True)
        self.assertFalse(cd_mid["first_packet_only_cue_diff"])

    def test_neg_duplicate_cue_and_group_c_cue_must_fail(self):
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"

        # 1. Duplicate cue in two segments of user.content
        fx_dup_seg = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_dup_seg["D"]["request_body"]["messages"][-1]["content"].append({"type": "text", "text": "\n\n" + cue_block})
        cd_dup_seg = self._run_cd_compare(fx_dup_seg["C"], fx_dup_seg["D"], expects_visible_cue=True)
        self.assertFalse(cd_dup_seg["first_packet_only_cue_diff"])
        self.assertEqual(cd_dup_seg["first_packet_diff_reason"], "duplicate_or_malformed_short_cue")

        # 2. Duplicate cue in same segment
        fx_dup_same = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_dup_same["D"]["request_body"]["messages"][-1]["content"][-1]["text"] += "\n\n" + cue_block
        cd_dup_same = self._run_cd_compare(fx_dup_same["C"], fx_dup_same["D"], expects_visible_cue=True)
        self.assertFalse(cd_dup_same["first_packet_only_cue_diff"])
        self.assertEqual(cd_dup_same["first_packet_diff_reason"], "duplicate_or_malformed_short_cue")

        # 3. Duplicate cue across system tail + user tail
        fx_dup_msg = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_dup_msg["D"]["request_body"]["messages"].insert(1, {"role": "system", "content": cue_block})
        cd_dup_msg = self._run_cd_compare(fx_dup_msg["C"], fx_dup_msg["D"], expects_visible_cue=True)
        self.assertFalse(cd_dup_msg["first_packet_only_cue_diff"])
        self.assertEqual(cd_dup_msg["first_packet_diff_reason"], "duplicate_or_malformed_short_cue")

        # 4. Cue present in Group C
        fx_c_cue = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_c_cue["C"]["request_body"]["messages"][-1]["content"].append({"type": "text", "text": "\n\n" + cue_block})
        cd_c_cue = self._run_cd_compare(fx_c_cue["C"], fx_c_cue["D"], expects_visible_cue=True)
        self.assertFalse(cd_c_cue["first_packet_only_cue_diff"])
        self.assertEqual(cd_c_cue["first_packet_diff_reason"], "group_c_contains_short_cue")

    def test_string_user_content_positive_and_extra_or_missing_lf_must_fail(self):
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"

        def _make_str_pair(c_user: str, d_user: str) -> tuple[dict, dict]:
            body_c = {
                "model": "w9-synth",
                "stream": True,
                "messages": [
                    {"role": "system", "content": self.NAV_SYS},
                    {"role": "user", "content": c_user},
                ],
                "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
            }
            body_d = {
                "model": "w9-synth",
                "stream": True,
                "messages": [
                    {"role": "system", "content": self.NAV_SYS},
                    {"role": "user", "content": d_user},
                ],
                "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
            }
            rec_c = _make_record(text=self.NAV_SYS + "\n" + c_user, declared_tools=["card_lore"])
            rec_c["request_body"] = body_c
            rec_d = _make_record(text=self.NAV_SYS + "\n" + d_user, declared_tools=["card_lore"])
            rec_d["request_body"] = body_d
            return rec_c, rec_d

        # Positive: exact string user.content + "\n\n" + cue_block
        rec_c, rec_d = _make_str_pair(self.CAT2_USER_PROMPT, self.CAT2_USER_PROMPT + "\n\n" + cue_block)
        cd_ok = self._run_cd_compare(rec_c, rec_d, expects_visible_cue=True)
        self.assertEqual(cd_ok["first_packet_compare_mode"], "structured")
        self.assertEqual(cd_ok["first_packet_cue_placement"], "user_string_appended")
        self.assertTrue(cd_ok["first_packet_only_cue_diff"])
        self.assertTrue(cd_ok["single_variable_short_cue_only"])

        # Negative 1: +1 extra LF in string user body
        rec_c_extra, rec_d_extra = _make_str_pair(
            self.CAT2_USER_PROMPT,
            self.CAT2_USER_PROMPT + "\n" + "\n\n" + cue_block,
        )
        cd_extra = self._run_cd_compare(rec_c_extra, rec_d_extra, expects_visible_cue=True)
        self.assertFalse(cd_extra["first_packet_only_cue_diff"])
        self.assertFalse(cd_extra["single_variable_short_cue_only"])
        self.assertEqual(cd_extra["first_packet_diff_reason"], "remaining_body_mismatch_after_cue_removal")

        # Negative 2: -1 missing LF in string user body
        rec_c_miss, rec_d_miss = _make_str_pair(
            self.CAT2_USER_PROMPT + "\n",
            self.CAT2_USER_PROMPT + "\n\n" + cue_block,
        )
        cd_miss = self._run_cd_compare(rec_c_miss, rec_d_miss, expects_visible_cue=True)
        self.assertFalse(cd_miss["first_packet_only_cue_diff"])
        self.assertFalse(cd_miss["single_variable_short_cue_only"])
        self.assertEqual(cd_miss["first_packet_diff_reason"], "remaining_body_mismatch_after_cue_removal")

        # Negative 3: Non-cue top-level request field differs (e.g. temperature)
        rec_c_field, rec_d_field = _make_str_pair(self.CAT2_USER_PROMPT, self.CAT2_USER_PROMPT + "\n\n" + cue_block)
        rec_c_field["request_body"]["temperature"] = 0.7
        rec_d_field["request_body"]["temperature"] = 0.8
        cd_field = self._run_cd_compare(rec_c_field, rec_d_field, expects_visible_cue=True)
        self.assertFalse(cd_field["first_packet_only_cue_diff"])
        self.assertFalse(cd_field["single_variable_short_cue_only"])
        self.assertEqual(cd_field["first_packet_diff_reason"], "remaining_body_mismatch_after_cue_removal")

    def test_standalone_system_cue_extra_outer_and_segment_fields_must_fail(self):
        cue_block = f"<recall_short_cue>\n{self.CAT2_VISIBLE_CUE}\n</recall_short_cue>"

        def _make_direct_pair(extra_system_msg: dict) -> tuple[dict, dict]:
            body_c = {
                "model": "w9-synth",
                "stream": True,
                "messages": [
                    {"role": "system", "content": self.NAV_SYS},
                    {"role": "user", "content": self.CAT2_USER_PROMPT},
                ],
                "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
            }
            body_d = {
                "model": "w9-synth",
                "stream": True,
                "messages": [
                    {"role": "system", "content": self.NAV_SYS},
                    extra_system_msg,
                    {"role": "user", "content": self.CAT2_USER_PROMPT},
                ],
                "tools": [{"type": "function", "function": {"name": "card_lore", "description": "neutral"}}],
            }
            rec_c = _make_record(text=self.NAV_SYS + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
            rec_c["request_body"] = body_c
            rec_d = _make_record(text=self.NAV_SYS + "\n" + cue_block + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
            rec_d["request_body"] = body_d
            return rec_c, rec_d

        # Positive control 1: normal standalone string system cue message (only role + content)
        rec_c_ok, rec_d_ok = _make_direct_pair({"role": "system", "content": cue_block})
        cd_ok = self._run_cd_compare(rec_c_ok, rec_d_ok, expects_visible_cue=True)
        self.assertTrue(cd_ok["first_packet_only_cue_diff"])
        self.assertTrue(cd_ok["single_variable_short_cue_only"])
        self.assertEqual(cd_ok["first_packet_cue_placement"], "system_tail_standalone")
        self.assertEqual(cd_ok["first_packet_diff_reason"], "ok")

        # Positive control 2: normal standalone single-segment system cue message (only role/content & type/text)
        rec_c_seg_ok, rec_d_seg_ok = _make_direct_pair(
            {"role": "system", "content": [{"type": "text", "text": cue_block}]}
        )
        cd_seg_ok = self._run_cd_compare(rec_c_seg_ok, rec_d_seg_ok, expects_visible_cue=True)
        self.assertTrue(cd_seg_ok["first_packet_only_cue_diff"])
        self.assertTrue(cd_seg_ok["single_variable_short_cue_only"])
        self.assertEqual(cd_seg_ok["first_packet_cue_placement"], "system_tail_segment_standalone")
        self.assertEqual(cd_seg_ok["first_packet_diff_reason"], "ok")

        # Repro 1 (negative): standalone string system cue with extra outer field name="extra-context"
        rec_c_name, rec_d_name = _make_direct_pair(
            {"role": "system", "content": cue_block, "name": "extra-context"}
        )
        cd_name = self._run_cd_compare(rec_c_name, rec_d_name, expects_visible_cue=True)
        self.assertFalse(cd_name["first_packet_only_cue_diff"])
        self.assertFalse(cd_name["single_variable_short_cue_only"])
        self.assertIn("extra_fields_in_standalone_cue_message", cd_name["first_packet_diff_reason"])

        # Repro 2 (negative): standalone single-segment system cue with extra segment field cache_control
        rec_c_cc, rec_d_cc = _make_direct_pair(
            {
                "role": "system",
                "content": [
                    {"type": "text", "text": cue_block, "cache_control": {"type": "ephemeral"}}
                ],
            }
        )
        cd_cc = self._run_cd_compare(rec_c_cc, rec_d_cc, expects_visible_cue=True)
        self.assertFalse(cd_cc["first_packet_only_cue_diff"])
        self.assertFalse(cd_cc["single_variable_short_cue_only"])
        self.assertIn("extra_fields_in_standalone_cue_segment", cd_cc["first_packet_diff_reason"])

        # Negative 3: standalone single-segment system cue with extra outer field name="extra-context"
        rec_c_seg_outer, rec_d_seg_outer = _make_direct_pair(
            {
                "role": "system",
                "name": "extra-context",
                "content": [{"type": "text", "text": cue_block}],
            }
        )
        cd_seg_outer = self._run_cd_compare(rec_c_seg_outer, rec_d_seg_outer, expects_visible_cue=True)
        self.assertFalse(cd_seg_outer["first_packet_only_cue_diff"])
        self.assertFalse(cd_seg_outer["single_variable_short_cue_only"])
        self.assertIn("extra_fields_in_standalone_cue_message", cd_seg_outer["first_packet_diff_reason"])

        # Negative 4: wrong segment type for Chat Completions messages ("input_text" instead of "text")
        rec_c_bad_type, rec_d_bad_type = _make_direct_pair(
            {"role": "system", "content": [{"type": "input_text", "text": cue_block}]}
        )
        cd_bad_type = self._run_cd_compare(rec_c_bad_type, rec_d_bad_type, expects_visible_cue=True)
        self.assertFalse(cd_bad_type["first_packet_only_cue_diff"])
        self.assertFalse(cd_bad_type["single_variable_short_cue_only"])
        self.assertIn("invalid_type_in_standalone_cue_segment", cd_bad_type["first_packet_diff_reason"])

        # Negative 5: segmented Pi popped user cue segment with extra cache_control field
        fx_user_cc = w9mat.build_synthetic_segmented_pi_cd_fixture(
            system_prompt=self.NAV_SYS,
            user_prompt=self.CAT2_USER_PROMPT,
            visible_cue=self.CAT2_VISIBLE_CUE,
        )
        fx_user_cc["D"]["request_body"]["messages"][-1]["content"][-1]["cache_control"] = {"type": "ephemeral"}
        cd_user_cc = self._run_cd_compare(fx_user_cc["C"], fx_user_cc["D"], expects_visible_cue=True)
        self.assertFalse(cd_user_cc["first_packet_only_cue_diff"])
        self.assertFalse(cd_user_cc["single_variable_short_cue_only"])
        self.assertIn("extra_fields_in_standalone_cue_segment", cd_user_cc["first_packet_diff_reason"])

        # Negative 6: Responses API standalone system cue with extra outer/inner field or wrong segment type
        body_resp_c = {
            "instructions": self.NAV_SYS,
            "input": [{"role": "user", "content": [{"type": "input_text", "text": self.CAT2_USER_PROMPT}]}],
            "tools": [{"type": "function", "name": "card_lore", "description": "neutral"}],
        }
        for bad_item, expected_reason in [
            (
                {"role": "system", "name": "extra-context", "content": [{"type": "input_text", "text": cue_block}]},
                "extra_fields_in_standalone_cue_message",
            ),
            (
                {"role": "system", "content": [{"type": "input_text", "text": cue_block, "cache_control": {"type": "ephemeral"}}]},
                "extra_fields_in_standalone_cue_segment",
            ),
            (
                {"role": "system", "content": [{"type": "text", "text": cue_block}]},
                "invalid_type_in_standalone_cue_segment",
            ),
        ]:
            body_resp_d = {
                "instructions": self.NAV_SYS,
                "input": [
                    bad_item,
                    {"role": "user", "content": [{"type": "input_text", "text": self.CAT2_USER_PROMPT}]},
                ],
                "tools": [{"type": "function", "name": "card_lore", "description": "neutral"}],
            }
            rc = _make_record(text=self.NAV_SYS + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
            rc["request_body"] = copy.deepcopy(body_resp_c)
            rd = _make_record(text=self.NAV_SYS + "\n" + cue_block + "\n" + self.CAT2_USER_PROMPT, declared_tools=["card_lore"])
            rd["request_body"] = body_resp_d
            cd_resp = self._run_cd_compare(rc, rd, expects_visible_cue=True)
            self.assertFalse(cd_resp["first_packet_only_cue_diff"])
            self.assertFalse(cd_resp["single_variable_short_cue_only"])
            self.assertIn(expected_reason, cd_resp["first_packet_diff_reason"])


if __name__ == "__main__":
    unittest.main()
