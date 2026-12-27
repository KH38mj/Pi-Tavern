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


if __name__ == "__main__":
    unittest.main()
