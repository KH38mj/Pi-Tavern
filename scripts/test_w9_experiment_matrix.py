#!/usr/bin/env python3
"""Unit tests for W9-3 experiment matrix negative controls (bidirectional misclassification)."""
from __future__ import annotations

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


if __name__ == "__main__":
    unittest.main()
