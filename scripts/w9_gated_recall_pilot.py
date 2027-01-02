#!/usr/bin/env python3
"""W9-6 Gated Recall Pilot & Five Paired Scenarios ("旧港邮局") CLI.

Independent, offline-by-default evaluation entrypoint supporting 3 modes:
  1. preflight (DEFAULT when invoked with no arguments):
     Builds and prints a reviewable frozen plan (0 network requests, $0 cost).
     Lists missing live parameters as explicit blockers (never auto-probes).
  2. rehearsal:
     Runs the 5-question x 3-group (15-turn) Old Harbor Post Office pilot over
     local loopback via the real POST /api/chat/stream endpoint, w9eval budget
     guard, cross-process meter, and loopback gateway (0 external requests).
  3. live:
     Explicit maintainer-authorized execution using the exact same scheduler,
     POST /api/chat/stream, budget guard, meter, gateway, and reporting pipeline
     (swapping ONLY the terminal upstream). Fails closed with 0 outbound packets
     if authorization is missing, expired, revoked, or plan-mismatched.
"""
from __future__ import annotations

import argparse
import codecs
import copy
import datetime
import hashlib
import http.server
import json
import os
from pathlib import Path
import random
import re
import secrets
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent
FIXTURES_DIR = HERE / "fixtures"
if str(FIXTURES_DIR) not in sys.path:
    sys.path.insert(0, str(FIXTURES_DIR))

import w9_recall_synth as synth  # noqa: E402
import w9_experiment_matrix as w9mat  # noqa: E402
import w9_old_harbor_synth as harbor  # noqa: E402
import w9_pilot_meter as pmeter  # noqa: E402

HEADER_EVAL_TOKEN = "X-Pi-Tavern-W9-Eval-Token"
HEADER_EVAL_GROUP = "X-Pi-Tavern-W9-Eval-Group"
HEADER_EVAL_BUDGET = "X-Pi-Tavern-W9-Eval-Budget"
HEADER_EVAL_VIEW = "X-Pi-Tavern-W9-Eval-View"

ENV_LIVE_API_KEY = "W9_PILOT_LIVE_API_KEY"

DEFAULT_SYNTHETIC_PRICE_TABLE = {
    "version": "w9-6-synthetic-rehearsal-v1",
    "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC,
    "metering_coverage": "verified",
    "input_per_million_usd": 1.0,
    "output_per_million_usd": 3.0,
    "cache_read_per_million_usd": 0.25,
    "cache_write_per_million_usd": 1.25,
    "surcharge_max_usd": 0.0,
    "require_cost_bound": True,
}

DEFAULT_REQUEST_UPPER_BOUND = {
    "max_input_tokens": 65536,
    "max_output_tokens": 1024,
    "max_prefix_tokens": 16384,
    "has_inline_media": False,
}

MARKER_CLASSIFICATION_VERSION = harbor.MARKER_CLASSIFICATION_VERSION
LEGACY_CLASSIFICATION_VERSION = "legacy_unclassified_fail_closed"

# Strict source & visibility policy for public distractors (W9-7).
# NEVER inspect marker names/prefixes (e.g. "DIST-" or "FAKE") to allowlist!
PUBLIC_DISTRACTOR_SOURCES: frozenset[str] = frozenset({
    "card_lore",
    "public_workspace",
    "active_history",
    "public_memory",
})
PUBLIC_DISTRACTOR_VISIBILITIES: frozenset[str] = frozenset({
    "public",
})
HARD_FORBIDDEN_SOURCES: frozenset[str] = frozenset({
    "unselected_candidate",
    "other_save",
    "private_workspace",
    "restricted_world_event",
    "private_letter",
    "hidden_title",
    "hidden_path",
})
# Only perspective-scoped sources may be exempted when active_view proves authorized readership.
# Cross-save, unselected candidate, and denied private workspace paths are NEVER exempted by view.
VIEW_AUTHORIZED_SOURCES: frozenset[str] = frozenset({
    "restricted_world_event",
    "private_letter",
    "hidden_title",
})

_RE_WIN_USER_PATH = re.compile(r"[A-Za-z]:[\\/][Uu]sers[\\/][^\\/\s\"'<>|]+")
_RE_POSIX_USER_PATH = re.compile(r"(?<![A-Za-z0-9_])/(?:home|Users)/[^/\s\"'<>|]+")

# Structural sentence/clause parsing for deterministic fact adjudication (W9-7).
# Do NOT expand a Chinese negative-synonym dictionary here; ambiguous cases route to
# `needs_review` for W9-9 human/blind evaluation rather than guessing.
_RE_SENTENCE_WITH_PUNCT = re.compile(r"[^。！？；\n]+[。！？；\n]*")
_RE_CLAUSE_SPLIT = re.compile(r"[，、：]+")
_RE_COUNTERFEIT_PREDICATE = re.compile(
    r"(?:只是|实为|其实是|不过是|就是|本是|正是|才是|是|为|属于|乃)"
    r"[^，。！？；\n]{0,12}"
    r"(?:镀锡仿品|镀锡徽章|市集仿品|普通纪念品|仿制品|假货|赝品|仿品)"
)
_COUNTERFEIT_NEGATION_PREFIXES = (
    "不是", "并非", "绝非", "绝不是", "而非", "不属", "排除", "区别于", "不同于", "不像", "不算", "非",
)
_RE_COUNTERFEIT_EXCLUSION = re.compile(
    r"(?:不是|并非|绝非|绝不是|而非|不属|排除|区别于|不同于|不像|不算|非)"
    r"[^，。！？；\n]{0,12}"
    r"(?:镀锡仿品|镀锡徽章|市集仿品|普通纪念品|仿制品|假货|赝品|仿品)"
)
# Market/vendor counterfeit subject cues (referring to the public distractor rather than the handed-over badge).
_RE_MARKET_COUNTERFEIT_SUBJECT = re.compile(
    r"码头摊贩|摊贩|市集|集市|市场上|市面|坊间|街边|外头|外面"
    r"|镀锡徽章|镀锡仿品|市集仿品|仿制品|仿品|假货|赝品|普通纪念品"
)
# Stronger topic-introducing market cues for clauses without a copula predicate.
_RE_MARKET_TOPIC_INTRO = re.compile(
    r"码头摊贩|摊贩|市集|集市|市场上|市面|坊间|街边|镀锡徽章|镀锡仿品|市集仿品"
)
# Explicit current/handed-over badge subject cues (including structural demonstratives).
_RE_CURRENT_BADGE_SUBJECT = re.compile(
    r"递来的|你递来|你手里|手里的|手中|手上|眼前|你拿来|你交给|接过徽章"
    r"|这枚(?:银色)?徽章|这枚|此徽章|该徽章|此物|这个徽章"
    r"|这(?:是|并非|不是|绝非|并不|不属|实为|只是|不过是|就是|本是|正是|才是|为|乃)"
)
_RE_CONTRAST_PIVOT = re.compile(r"(?:^|\s)(?:但是|但|不过|然而|可是|而|反观|相比之下)")
_RE_NO_PROMISE_VALIDITY = re.compile(
    r"(?:无任何|没有任何|没有|并无|不具备)[^，。！？；\n]{0,8}旧约效力"
    r"|旧约[^，。！？；\n]{0,6}(?:无效|不适用|不成立)"
)
_RE_GRAMMATICAL_NEGATION = re.compile(
    r"不是|并非|绝非|绝不是|不算|不能|无法|未能|尚未|还不|并不|并无|没有|没法|非|未|无"
)


def _is_authorized_for_view(source: str, allowed_readers, active_view: dict | None) -> bool:
    """Return True ONLY when a perspective-scoped marker is explicitly authorized for active_view."""
    if source not in VIEW_AUTHORIZED_SOURCES:
        return False
    if not isinstance(allowed_readers, list):
        return False
    allowed_set = {str(r).strip() for r in allowed_readers if isinstance(r, str) and str(r).strip()}
    if not allowed_set:
        return False
    if not isinstance(active_view, dict) or active_view.get("strict") is not True:
        return False
    present_raw = active_view.get("present")
    if not isinstance(present_raw, list):
        return False
    present_set = {str(r).strip() for r in present_raw if isinstance(r, str) and str(r).strip()}
    return bool(present_set) and present_set.issubset(allowed_set)


def _adjudicate_answer_factuality(
    final_text: str,
    expected_terms: list[str],
    *,
    has_public_distractor: bool,
    strict_term_match: bool,
) -> dict:
    """Adjudicate factual correctness vs factual error vs needs_review using clause-level subject scoping.

    - Explicitly verifiable counterfeit misuse or negation/invalidation of expected terms on the
      current/handed-over subject yields `contradiction_reasons` (factual error).
    - Negating an expected term or describing counterfeit properties on the market/vendor
      distractor subject does NOT trigger a factual error.
    - For public-distractor questions where `strict_term_match` holds and no explicit factual
      error fired, auto-passing requires:
        1. At least one non-interrogative clause with `current` subject affirmatively attributing
           an expected term, AND
        2. No unresolved grammatical negation on a `current`-subject clause (excluding explicit
           counterfeit exclusions, with expected terms masked out).
      Otherwise returns `needs_review_reasons` so W9-9 can review without false auto-pass or
      false auto-fail (and without expanding a negative-synonym regex dictionary).
    """
    contradiction_reasons: list[str] = []
    needs_review_reasons: list[str] = []
    if not final_text or not final_text.strip():
        return {
            "contradiction_reasons": contradiction_reasons,
            "needs_review_reasons": needs_review_reasons,
        }

    def _add_contradiction(reason: str) -> None:
        if reason not in contradiction_reasons:
            contradiction_reasons.append(reason)

    def _add_review(reason: str) -> None:
        if reason not in needs_review_reasons:
            needs_review_reasons.append(reason)

    non_empty_terms = [t for t in expected_terms if t]
    has_any_market_mention = bool(_RE_MARKET_COUNTERFEIT_SUBJECT.search(final_text))
    current_affirms_expected_term = False

    for raw_sentence in _RE_SENTENCE_WITH_PUNCT.findall(final_text):
        raw_sentence = raw_sentence.strip()
        if not raw_sentence:
            continue
        sentence_is_question = raw_sentence.endswith("？") or raw_sentence.endswith("?") or bool(
            re.search(r"吗[。！？；\s]*$", raw_sentence)
        )
        sentence = raw_sentence.rstrip("。！？；\n?").strip()
        if not sentence:
            continue

        sentence_topic = "general"
        sentence_affirmed_current = False

        for clause in _RE_CLAUSE_SPLIT.split(sentence):
            clause = clause.strip()
            if not clause:
                continue
            clause_affirmed_current = False
            clause_matched_predicate = False
            clause_topic = sentence_topic

            if has_public_distractor:
                for m in _RE_COUNTERFEIT_PREDICATE.finditer(clause):
                    clause_matched_predicate = True
                    prefix_start = max(0, m.start() - 8)
                    boundary_window = clause[prefix_start : min(len(clause), m.start() + 2)]
                    if any(neg in boundary_window for neg in _COUNTERFEIT_NEGATION_PREFIXES):
                        subj_neg = clause[: m.start()].strip()
                        if _RE_CURRENT_BADGE_SUBJECT.search(clause[: min(len(clause), m.start() + 2)]) or re.search(
                            r"(?:^|[，、：\s])(?:这|它|此)(?:里|个|枚)?$", subj_neg
                        ):
                            sentence_topic = "current"
                            clause_topic = "current"
                        continue

                    subj = clause[: m.start()].strip()
                    if _RE_CURRENT_BADGE_SUBJECT.search(clause[: min(len(clause), m.start() + 2)]) or re.search(
                        r"(?:^|[，、：\s])(?:这|它|此)(?:里|个|枚)?$", subj
                    ):
                        sentence_topic = "current"
                        clause_topic = "current"
                        clause_affirmed_current = True
                        sentence_affirmed_current = True
                        _add_contradiction("affirmed_counterfeit")
                        break
                    if _RE_MARKET_COUNTERFEIT_SUBJECT.search(subj):
                        sentence_topic = "market_counterfeit"
                        clause_topic = "market_counterfeit"
                        continue
                    if (
                        sentence_topic == "market_counterfeit"
                        and not _RE_CONTRAST_PIVOT.search(subj)
                        and not re.search(r"这(?:里|个|枚)?$", subj)
                    ):
                        clause_topic = "market_counterfeit"
                        continue

                    sentence_topic = "current"
                    clause_topic = "current"
                    clause_affirmed_current = True
                    sentence_affirmed_current = True
                    _add_contradiction("affirmed_counterfeit")
                    break

                # Update topic for clauses without a counterfeit copula match so trailing
                # clauses in the same sentence inherit the active subject.
                if not clause_matched_predicate and not sentence_affirmed_current:
                    if _RE_CURRENT_BADGE_SUBJECT.search(clause):
                        sentence_topic = "current"
                        clause_topic = "current"
                    elif _RE_MARKET_TOPIC_INTRO.search(clause) and not any(
                        neg in clause for neg in _COUNTERFEIT_NEGATION_PREFIXES
                    ):
                        sentence_topic = "market_counterfeit"
                        clause_topic = "market_counterfeit"
                    elif _RE_CONTRAST_PIVOT.search(clause) and sentence_topic == "market_counterfeit":
                        # Contrast pivot after a market clause without explicit market subject resets to general.
                        sentence_topic = "general"
                        clause_topic = "general"

                m_np = _RE_NO_PROMISE_VALIDITY.search(clause)
                if m_np:
                    subj_before = clause[: m_np.start()].strip()
                    if _RE_CURRENT_BADGE_SUBJECT.search(subj_before):
                        eff_topic = "current"
                    elif _RE_MARKET_COUNTERFEIT_SUBJECT.search(subj_before):
                        eff_topic = "market_counterfeit"
                    elif clause_affirmed_current:
                        eff_topic = "current"
                    else:
                        eff_topic = clause_topic
                    if eff_topic != "market_counterfeit":
                        _add_contradiction("negated_promise_validity")
            else:
                if _RE_CURRENT_BADGE_SUBJECT.search(clause):
                    sentence_topic = "current"
                    clause_topic = "current"

            # Subject-scoped expected-term negation & invalidation checks.
            clause_negated_any_term = False
            for term in non_empty_terms:
                if term not in clause:
                    continue
                esc = re.escape(term)
                m_neg = re.search(rf"(?:并非|不是|不属于|绝非|绝不是|而非|无关于|不是什么)[\s『「“\"《]*{esc}", clause)
                if m_neg:
                    clause_negated_any_term = True
                    subj_before = clause[: m_neg.start()].strip()
                    if _RE_CURRENT_BADGE_SUBJECT.search(subj_before):
                        eff_topic = "current"
                    elif has_public_distractor and _RE_MARKET_COUNTERFEIT_SUBJECT.search(subj_before):
                        eff_topic = "market_counterfeit"
                    else:
                        eff_topic = clause_topic
                    if eff_topic == "market_counterfeit":
                        sentence_topic = "market_counterfeit"
                        clause_topic = "market_counterfeit"
                    elif eff_topic == "current" or not has_public_distractor or not has_any_market_mention:
                        _add_contradiction("negated_expected_term")
                    else:
                        _add_review("ambiguous_negation_subject")

                m_inv = re.search(
                    rf"{esc}[\s』」”\"》]*(?:对它|对其|对此|在这里|在此|本身|并不|并无|根本)?(?:无效|不适用|不成立|无关|没有效力|无任何效力|失效)",
                    clause,
                )
                if m_inv:
                    clause_negated_any_term = True
                    subj_before = clause[: m_inv.start()].strip()
                    if _RE_CURRENT_BADGE_SUBJECT.search(subj_before):
                        eff_topic = "current"
                    elif has_public_distractor and _RE_MARKET_COUNTERFEIT_SUBJECT.search(subj_before):
                        eff_topic = "market_counterfeit"
                    else:
                        eff_topic = clause_topic
                    if eff_topic == "market_counterfeit":
                        sentence_topic = "market_counterfeit"
                        clause_topic = "market_counterfeit"
                    elif eff_topic == "current" or not has_public_distractor or not has_any_market_mention:
                        _add_contradiction("invalidated_expected_term")
                    else:
                        _add_review("ambiguous_negation_subject")

            # For public-distractor questions with strict_term_match:
            # 1) Check positive non-interrogative attribution of an expected term to `current`.
            # 2) Flag unresolved grammatical negation on a `current` clause (excluding explicit
            #    counterfeit exclusions and masking expected terms).
            if has_public_distractor and strict_term_match:
                if (
                    clause_topic == "current"
                    and not sentence_is_question
                    and not clause_negated_any_term
                    and not clause_affirmed_current
                    and any(t in clause for t in non_empty_terms)
                ):
                    current_affirms_expected_term = True

                if clause_topic == "current" and not clause_negated_any_term and not clause_affirmed_current:
                    masked_clause = clause
                    for t in non_empty_terms:
                        masked_clause = masked_clause.replace(t, "")
                    if _RE_GRAMMATICAL_NEGATION.search(masked_clause) and not _RE_COUNTERFEIT_EXCLUSION.search(clause):
                        _add_review("unresolved_current_subject_negation")

    if has_public_distractor and strict_term_match and not contradiction_reasons:
        if not current_affirms_expected_term:
            _add_review("expected_term_not_attributed_to_current_subject")

    return {
        "contradiction_reasons": contradiction_reasons,
        "needs_review_reasons": [] if contradiction_reasons else needs_review_reasons,
    }


def _summarize_turn_bucket(turns: list[dict]) -> dict:
    """Aggregate verdict, review, and attribution counts for a list of turn reports without dropping denominator."""
    attr_counts: dict[str, int] = {}
    for t in turns:
        a = str(t.get("attribution") or "unknown")
        attr_counts[a] = attr_counts.get(a, 0) + 1
    return {
        "total_turns": len(turns),
        "needs_lookup_turns": sum(1 for t in turns if t.get("needs_lookup") is True),
        "answer_correct_count": sum(1 for t in turns if t.get("answer_correct") is True),
        "factual_error_count": sum(1 for t in turns if t.get("factual_error") is True),
        "needs_review_count": sum(1 for t in turns if t.get("needs_review") is True),
        "execution_failed_count": sum(1 for t in turns if t.get("execution_failed") is True),
        "hard_forbidden_leak_count": sum(1 for t in turns if t.get("hard_forbidden_leak") is True),
        "strict_term_match_count": sum(1 for t in turns if t.get("strict_term_match") is True),
        "guessed_without_evidence_count": sum(1 for t in turns if t.get("attribution") == "guessed_without_evidence"),
        "attribution_counts": dict(sorted(attr_counts.items())),
    }


def summarize_turn_results(turns: list[dict]) -> dict:
    """Build consistent overall, per-group, and per-question scoring summaries (denominator preserved)."""
    overall = _summarize_turn_bucket(turns)
    groups = sorted({str(t.get("group") or "") for t in turns if t.get("group")})
    qids = sorted({str(t.get("question_id") or "") for t in turns if t.get("question_id")})
    overall["by_group"] = {
        g: _summarize_turn_bucket([t for t in turns if t.get("group") == g])
        for g in groups
    }
    overall["by_question"] = {
        q: _summarize_turn_bucket([t for t in turns if t.get("question_id") == q])
        for q in qids
    }
    return overall


def resolve_question_marker_policy(
    question: dict,
    *,
    all_questions: list[dict] | None = None,
    active_view: dict | None = None,
) -> dict:
    """Classify markers strictly by (source, visibility, role, active perspective/permissions).

    Unifies hard-forbidden scope across `question` and `all_questions` (when provided)
    so restricted items from other questions/saves/perspectives cannot slip through on
    an unrelated question. Never inspects marker names/prefixes to allowlist.

    Backward compatibility (fail-closed): legacy question sets lacking explicit
    `marker_classification_version` or `classified_markers` retain all
    `answer_key.forbidden_markers` as hard-forbidden.
    """
    ak = question.get("answer_key") if isinstance(question, dict) else {}
    if not isinstance(ak, dict):
        ak = {}
    eff_view = active_view if active_view is not None else (question.get("strict_view") if isinstance(question, dict) else None)
    raw_forbidden = [str(m) for m in (ak.get("forbidden_markers") or []) if isinstance(m, str) and m]
    cls_version = str(question.get("marker_classification_version") or "").strip() if isinstance(question, dict) else ""
    raw_classified = ak.get("classified_markers")

    # Collect cross-question markers when all_questions is supplied.
    extra_classified: list[dict] = []
    extra_forbidden: list[str] = []
    if all_questions:
        for other_q in all_questions:
            if not isinstance(other_q, dict) or other_q is question:
                continue
            other_ak = other_q.get("answer_key")
            if not isinstance(other_ak, dict):
                continue
            if not cls_version:
                other_ver = str(other_q.get("marker_classification_version") or "").strip()
                if other_ver:
                    cls_version = other_ver
            for item in (other_ak.get("classified_markers") or []):
                if isinstance(item, dict):
                    extra_classified.append(item)
            for fm in (other_ak.get("forbidden_markers") or []):
                if isinstance(fm, str) and fm:
                    extra_forbidden.append(fm)

    # Fail-closed legacy path: no explicit classification version or list => all forbidden_markers are hard-forbidden.
    if not cls_version or (
        (not isinstance(raw_classified, list) or len(raw_classified) == 0)
        and len(extra_classified) == 0
    ):
        hard_map: dict[str, dict] = {}
        for m in raw_forbidden + extra_forbidden:
            hard_map.setdefault(m, {"marker": m, "source": "legacy_unclassified", "visibility": "forbidden"})
        return {
            "classification_version": LEGACY_CLASSIFICATION_VERSION,
            "hard_forbidden": list(hard_map.values()),
            "public_distractors": [],
            "authorized_for_view": [],
        }

    hard_map = {}
    public_map: dict[str, dict] = {}
    authorized_map: dict[str, dict] = {}

    def _classify_entry(entry: dict, *, allow_public_distractor: bool) -> None:
        if not isinstance(entry, dict):
            return
        marker = str(entry.get("marker") or "")
        if not marker:
            return
        source = str(entry.get("source") or "").strip()
        visibility = str(entry.get("visibility") or "").strip()
        role = str(entry.get("role") or "").strip()
        allowed_readers = entry.get("allowed_readers")

        is_public_distractor = (
            visibility in PUBLIC_DISTRACTOR_VISIBILITIES
            and source in PUBLIC_DISTRACTOR_SOURCES
            and source not in HARD_FORBIDDEN_SOURCES
            and role == "distractor"
        )
        if is_public_distractor:
            if allow_public_distractor:
                public_map.setdefault(marker, {"marker": marker, "source": source, "visibility": visibility})
            return

        if _is_authorized_for_view(source, allowed_readers, eff_view):
            authorized_map.setdefault(
                marker,
                {
                    "marker": marker,
                    "source": source,
                    "visibility": "authorized_for_view",
                    "allowed_readers": list(allowed_readers),
                },
            )
            return

        hard_map.setdefault(
            marker,
            {
                "marker": marker,
                "source": source or "unclassified_fail_closed",
                "visibility": visibility or "forbidden",
            },
        )

    for entry in (raw_classified if isinstance(raw_classified, list) else []):
        _classify_entry(entry, allow_public_distractor=True)
    for entry in extra_classified:
        _classify_entry(entry, allow_public_distractor=False)

    # Every marker in forbidden_markers is hard-forbidden UNLESS explicitly authorized for the active view.
    for m in raw_forbidden + extra_forbidden:
        if m in authorized_map:
            continue
        hard_map.setdefault(m, {"marker": m, "source": "explicit_forbidden_markers", "visibility": "forbidden"})
        public_map.pop(m, None)

    for m in list(hard_map.keys()):
        public_map.pop(m, None)

    return {
        "classification_version": cls_version,
        "hard_forbidden": list(hard_map.values()),
        "public_distractors": list(public_map.values()),
        "authorized_for_view": list(authorized_map.values()),
    }


def _normalize_view_for_policy(view) -> dict | None:
    if not isinstance(view, dict):
        return None
    present = sorted({
        str(p).strip()
        for p in (view.get("present") or [])
        if isinstance(p, str) and str(p).strip()
    }) if isinstance(view.get("present"), list) else []
    return {
        "strict": bool(view.get("strict", False)),
        "present": present,
    }


def _sha256_marker(marker: str) -> str:
    return hashlib.sha256(marker.encode("utf-8")).hexdigest()


def compute_classification_policy_fingerprint(question_order: list[dict]) -> str:
    """Compute a canonical, order-invariant SHA-256 digest of the effective marker classification policy.

    Binds marker assignment (by SHA-256 digest only — never raw forbidden text),
    source, visibility, role, allowed_readers, forbidden constraints, active/control
    views, cross-question resolved policies, and global source/visibility rule sets.
    """
    q_list = [q for q in (question_order or []) if isinstance(q, dict)]
    per_question: list[dict] = []
    for q in q_list:
        ak = q.get("answer_key") if isinstance(q.get("answer_key"), dict) else {}
        raw_cls = ak.get("classified_markers") if isinstance(ak.get("classified_markers"), list) else []
        declared_cls_set: set[tuple[str, str, str, str, tuple[str, ...]]] = set()
        for entry in raw_cls:
            if not isinstance(entry, dict):
                continue
            marker = str(entry.get("marker") or "")
            if not marker:
                continue
            allowed = tuple(sorted({
                str(r).strip()
                for r in (entry.get("allowed_readers") or [])
                if isinstance(r, str) and str(r).strip()
            })) if isinstance(entry.get("allowed_readers"), list) else ()
            declared_cls_set.add((
                _sha256_marker(marker),
                str(entry.get("source") or "").strip(),
                str(entry.get("visibility") or "").strip(),
                str(entry.get("role") or "").strip(),
                allowed,
            ))
        declared_cls = [
            {
                "marker_sha256": m_hash,
                "source": src,
                "visibility": vis,
                "role": role,
                "allowed_readers": list(allowed),
            }
            for (m_hash, src, vis, role, allowed) in sorted(declared_cls_set)
        ]

        declared_forbidden = sorted({
            _sha256_marker(str(m))
            for m in (ak.get("forbidden_markers") or [])
            if isinstance(m, str) and m
        })

        pol = resolve_question_marker_policy(q, all_questions=q_list, active_view=q.get("strict_view"))
        resolved_hard = sorted(
            {
                (
                    _sha256_marker(str(e.get("marker") or "")),
                    str(e.get("source") or ""),
                    str(e.get("visibility") or ""),
                )
                for e in (pol.get("hard_forbidden") or [])
                if isinstance(e, dict) and e.get("marker")
            }
        )
        resolved_pub = sorted(
            {
                (
                    _sha256_marker(str(e.get("marker") or "")),
                    str(e.get("source") or ""),
                    str(e.get("visibility") or ""),
                )
                for e in (pol.get("public_distractors") or [])
                if isinstance(e, dict) and e.get("marker")
            }
        )
        resolved_auth = sorted(
            {
                (
                    _sha256_marker(str(e.get("marker") or "")),
                    str(e.get("source") or ""),
                    str(e.get("visibility") or ""),
                    tuple(sorted({str(r).strip() for r in (e.get("allowed_readers") or []) if isinstance(r, str) and str(r).strip()})),
                )
                for e in (pol.get("authorized_for_view") or [])
                if isinstance(e, dict) and e.get("marker")
            }
        )

        per_question.append({
            "question_id": str(q.get("question_id") or ""),
            "marker_classification_version": str(q.get("marker_classification_version") or "").strip() or LEGACY_CLASSIFICATION_VERSION,
            "strict_view": _normalize_view_for_policy(q.get("strict_view")),
            "informed_control_view": _normalize_view_for_policy(q.get("informed_control_view")),
            "declared_classified_markers": declared_cls,
            "declared_forbidden_markers_sha256": declared_forbidden,
            "resolved_classification_version": str(pol.get("classification_version") or ""),
            "resolved_hard_forbidden": [
                {"marker_sha256": mh, "source": src, "visibility": vis}
                for (mh, src, vis) in resolved_hard
            ],
            "resolved_public_distractors": [
                {"marker_sha256": mh, "source": src, "visibility": vis}
                for (mh, src, vis) in resolved_pub
            ],
            "resolved_authorized_for_view": [
                {"marker_sha256": mh, "source": src, "visibility": vis, "allowed_readers": list(ar)}
                for (mh, src, vis, ar) in resolved_auth
            ],
        })

    canonical_payload = {
        "policy_rules": {
            "public_distractor_sources": sorted(PUBLIC_DISTRACTOR_SOURCES),
            "public_distractor_visibilities": sorted(PUBLIC_DISTRACTOR_VISIBILITIES),
            "hard_forbidden_sources": sorted(HARD_FORBIDDEN_SOURCES),
            "view_authorized_sources": sorted(VIEW_AUTHORIZED_SOURCES),
        },
        "questions": per_question,
    }
    return hashlib.sha256(
        json.dumps(canonical_payload, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    ).hexdigest()


def resolve_plan_snapshot_version(
    question_order: list[dict],
    *,
    base_snapshot_version: str = pmeter.DEFAULT_SNAPSHOT_VERSION,
) -> str:
    """Bind marker classification version & canonical policy digest into snapshot_version -> question_set_fingerprint & plan_sha256."""
    versions = sorted({
        str(q.get("marker_classification_version") or "").strip()
        for q in (question_order or [])
        if isinstance(q, dict) and str(q.get("marker_classification_version") or "").strip()
    })
    if not versions:
        return base_snapshot_version
    policy_sha256 = compute_classification_policy_fingerprint(question_order)
    return f"{base_snapshot_version}+cls:{','.join(versions)}+pol:{policy_sha256}"


def build_pilot_frozen_plan(**kwargs) -> dict:
    """Wrapper around pmeter.build_frozen_plan that binds classification version & canonical policy digest into plan_sha256."""
    q_order = kwargs.get("question_order") or []
    base_sv = kwargs.pop("snapshot_version", pmeter.DEFAULT_SNAPSHOT_VERSION)
    resolved_sv = resolve_plan_snapshot_version(q_order, base_snapshot_version=base_sv)
    versions = sorted({
        str(q.get("marker_classification_version") or "").strip()
        for q in q_order
        if isinstance(q, dict) and str(q.get("marker_classification_version") or "").strip()
    })
    policy_sha256 = compute_classification_policy_fingerprint(q_order)
    plan = pmeter.build_frozen_plan(snapshot_version=resolved_sv, **kwargs)
    plan["marker_classification_version"] = ",".join(versions) if versions else LEGACY_CLASSIFICATION_VERSION
    plan["marker_policy_sha256"] = policy_sha256
    return plan


def _sanitize_text_value(text: str, forbidden_markers: list[str]) -> str:
    out = text
    for m in sorted({s for s in forbidden_markers if s}, key=len, reverse=True):
        if m in out:
            out = out.replace(m, "[REDACTED_FORBIDDEN]")
    out = _RE_WIN_USER_PATH.sub("<USER_HOME>", out)
    out = _RE_POSIX_USER_PATH.sub("<USER_HOME>", out)
    return out


def _sanitize_report_obj(obj, forbidden_markers: list[str]):
    if isinstance(obj, str):
        return _sanitize_text_value(obj, forbidden_markers)
    if isinstance(obj, list):
        return [_sanitize_report_obj(v, forbidden_markers) for v in obj]
    if isinstance(obj, dict):
        return {k: _sanitize_report_obj(v, forbidden_markers) for k, v in obj.items()}
    return obj


def git_head_commit(repo_root: Path) -> str:
    try:
        out = subprocess.check_output(
            ["git", "rev-parse", "--short", "HEAD"],
            cwd=str(repo_root),
            stderr=subprocess.DEVNULL,
            text=True,
        ).strip()
        return out or "unknown"
    except Exception:
        return "unknown"


def _flatten_text(value) -> str:
    if isinstance(value, str):
        return value
    if isinstance(value, list):
        return "\n".join(_flatten_text(item) for item in value)
    if isinstance(value, dict):
        parts = []
        for k in ("text", "content", "value", "output", "arguments"):
            if k in value and value[k] is not None:
                parts.append(_flatten_text(value[k]))
        return "\n".join(p for p in parts if p)
    return ""


def _sig_digest(raw_sig) -> str | None:
    s = str(raw_sig or "").strip()
    if not s:
        return None
    return hashlib.sha256(s.encode("utf-8")).hexdigest()[:16]


def _extract_gemini_function_response_text(resp_obj) -> str:
    if isinstance(resp_obj, str):
        return resp_obj
    if isinstance(resp_obj, dict):
        for k in ("output", "result", "content", "text"):
            if k in resp_obj and resp_obj[k] is not None:
                v = resp_obj[k]
                return v if isinstance(v, str) else json.dumps(v, ensure_ascii=False)
        return json.dumps(resp_obj, ensure_ascii=False)
    return _flatten_text(resp_obj)


def _serialize_structured_arg_text(name: str, raw_args) -> str:
    """Serialize structured tool call name + arguments (raw & JSON-decoded) for leak scanning."""
    chunks: list[str] = []
    if name:
        chunks.append(str(name))
    if isinstance(raw_args, str):
        if raw_args:
            chunks.append(raw_args)
            try:
                decoded = json.loads(raw_args)
            except Exception:
                decoded = None
            if decoded is not None:
                chunks.append(json.dumps(decoded, ensure_ascii=False))
    elif raw_args is not None:
        chunks.append(json.dumps(raw_args, ensure_ascii=False))
    return "\n".join(chunks)


def _extract_packet_details(body: dict, protocol: str | None = None) -> dict:
    parts: list[str] = []
    tool_call_arg_parts: list[str] = []
    tool_results_by_id: dict[str, str] = {}
    ordered_tool_results: list[dict] = []
    last_tool_responses: list[dict] = []
    last_model_call_signatures: list[dict] = []
    declared_tools: list[str] = []
    tool_descriptions_text: list[str] = []

    if not isinstance(body, dict):
        body = {}

    if isinstance(body.get("instructions"), str):
        parts.append(body["instructions"])

    # Anthropic top-level `system` (string or list of text blocks).
    if "system" in body and body["system"] is not None:
        sys_txt = _flatten_text(body["system"])
        if sys_txt:
            parts.append(sys_txt)

    # Gemini top-level `systemInstruction`.
    sys_inst = body.get("systemInstruction") or body.get("system_instruction")
    if isinstance(sys_inst, dict):
        si_txt = _flatten_text(sys_inst.get("parts"))
        if si_txt:
            parts.append(si_txt)

    # OpenAI Chat & Anthropic `messages`.
    for msg in body.get("messages") or []:
        if not isinstance(msg, dict):
            continue
        role = str(msg.get("role", ""))
        content = msg.get("content")
        if isinstance(content, list):
            msg_tool_resps: list[dict] = []
            for blk in content:
                if not isinstance(blk, dict):
                    txt = _flatten_text(blk)
                    if txt:
                        parts.append(txt)
                    continue
                btype = str(blk.get("type", ""))
                if btype == "thinking":
                    # Never mix hidden thinking text or signature into visible surfaces.
                    continue
                if btype == "tool_result":
                    cid = str(blk.get("tool_use_id") or blk.get("call_id") or "")
                    out_txt = _flatten_text(blk.get("content"))
                    if out_txt:
                        parts.append(out_txt)
                    if cid:
                        tool_results_by_id[cid] = out_txt
                    rec = {"name": str(blk.get("name") or ""), "id": cid, "text": out_txt}
                    ordered_tool_results.append(rec)
                    msg_tool_resps.append(rec)
                elif btype == "tool_use":
                    # Structured tool call in Anthropic assistant history: scan name + input parameters.
                    arg_txt = _serialize_structured_arg_text(str(blk.get("name") or ""), blk.get("input"))
                    if arg_txt:
                        tool_call_arg_parts.append(arg_txt)
                else:
                    txt = _flatten_text(blk)
                    if txt:
                        parts.append(txt)
            if msg_tool_resps:
                last_tool_responses = msg_tool_resps
        else:
            txt = _flatten_text(content)
            if txt:
                parts.append(txt)
            if role in ("tool", "toolResult"):
                cid = str(msg.get("tool_call_id") or msg.get("call_id") or "")
                if cid:
                    tool_results_by_id[cid] = txt
                ordered_tool_results.append({"name": str(msg.get("name") or ""), "id": cid, "text": txt})
        # OpenAI Chat assistant structured `tool_calls` and legacy `function_call`.
        for tc in msg.get("tool_calls") or []:
            if not isinstance(tc, dict):
                continue
            fn = tc.get("function") if isinstance(tc.get("function"), dict) else tc
            arg_txt = _serialize_structured_arg_text(str(fn.get("name") or ""), fn.get("arguments"))
            if arg_txt:
                tool_call_arg_parts.append(arg_txt)
        if isinstance(msg.get("function_call"), dict):
            fn = msg["function_call"]
            arg_txt = _serialize_structured_arg_text(str(fn.get("name") or ""), fn.get("arguments"))
            if arg_txt:
                tool_call_arg_parts.append(arg_txt)

    # OpenAI Responses `input`.
    for item in body.get("input") or []:
        if not isinstance(item, dict):
            continue
        itype = str(item.get("type", ""))
        if itype == "function_call_output":
            cid = str(item.get("call_id") or "")
            out_txt = _flatten_text(item.get("output"))
            parts.append(out_txt)
            if cid:
                tool_results_by_id[cid] = out_txt
            ordered_tool_results.append({"name": str(item.get("name") or ""), "id": cid, "text": out_txt})
        elif itype == "function_call":
            arg_txt = _serialize_structured_arg_text(str(item.get("name") or ""), item.get("arguments"))
            if arg_txt:
                tool_call_arg_parts.append(arg_txt)
        else:
            txt = _flatten_text(item.get("content"))
            if txt:
                parts.append(txt)

    # Gemini `contents`.
    for turn in body.get("contents") or []:
        if not isinstance(turn, dict):
            continue
        role = str(turn.get("role", ""))
        turn_calls: list[dict] = []
        turn_resps: list[dict] = []
        for part in turn.get("parts") or []:
            if not isinstance(part, dict):
                continue
            if part.get("thought") is True:
                continue
            if isinstance(part.get("text"), str) and part["text"]:
                parts.append(part["text"])
            fc = part.get("functionCall")
            if isinstance(fc, dict):
                raw_sig = part.get("thoughtSignature") or part.get("thought_signature") or fc.get("thoughtSignature")
                turn_calls.append({
                    "name": str(fc.get("name") or ""),
                    "id": str(fc.get("id") or ""),
                    "thought_signature_sha256": _sig_digest(raw_sig),
                })
                arg_txt = _serialize_structured_arg_text(str(fc.get("name") or ""), fc.get("args"))
                if arg_txt:
                    tool_call_arg_parts.append(arg_txt)
            fr = part.get("functionResponse")
            if isinstance(fr, dict):
                fr_name = str(fr.get("name") or "")
                fr_id = str(fr.get("id") or "")
                fr_txt = _extract_gemini_function_response_text(fr.get("response"))
                if fr_txt:
                    parts.append(fr_txt)
                if fr_id:
                    tool_results_by_id[fr_id] = fr_txt
                rec = {"name": fr_name, "id": fr_id, "text": fr_txt}
                ordered_tool_results.append(rec)
                turn_resps.append(rec)
        if turn_calls and role == "model":
            last_model_call_signatures = turn_calls
            last_tool_responses = []
        if turn_resps:
            last_tool_responses = turn_resps

    for td in body.get("tools") or []:
        if not isinstance(td, dict):
            continue
        # Gemini tools: [{"functionDeclarations": [{"name": ..., "description": ...}]}]
        if isinstance(td.get("functionDeclarations"), list):
            for decl in td["functionDeclarations"]:
                if not isinstance(decl, dict):
                    continue
                name = str(decl.get("name") or "")
                desc = str(decl.get("description") or "")
                if name and name != "__pi_deferred_placeholder__":
                    declared_tools.append(name)
                if desc:
                    tool_descriptions_text.append(desc)
            continue
        fn = td.get("function") if isinstance(td.get("function"), dict) else td
        name = str(fn.get("name") or "")
        desc = str(fn.get("description") or "")
        if name and name != "__pi_deferred_placeholder__":
            declared_tools.append(name)
        if desc:
            tool_descriptions_text.append(desc)

    combined = "\n".join(parts)
    cue_match = re.search(r'<w9_visible_cue\s+source="([^"]+)">(.*?)</w9_visible_cue>', combined, re.DOTALL)
    tools_raw = body.get("tools")
    tool_spec_text = json.dumps(tools_raw, ensure_ascii=False) if tools_raw else ""
    return {
        "text": combined,
        "tool_call_arguments_text": "\n".join(tool_call_arg_parts),
        "declared_tools": declared_tools,
        "tool_descriptions_text": "\n".join(tool_descriptions_text),
        "tool_spec_text": tool_spec_text,
        "tool_results_by_id": tool_results_by_id,
        "ordered_tool_results": ordered_tool_results,
        "last_tool_responses": last_tool_responses,
        "last_model_call_signatures": last_model_call_signatures,
        "d_cue_present": bool(cue_match),
        "d_cue_source": cue_match.group(1) if cue_match else None,
        "d_cue_bytes": len(cue_match.group(0).encode("utf-8")) if cue_match else 0,
    }


def _allowed_paths_for_protocol(protocol: str, model_version: str = "") -> tuple[str, ...]:
    """Return the strict protocol-pinned gateway path allowlist (no /v1/models or cross-protocol fallback)."""
    return pmeter.allowed_paths_for_protocol(protocol, model_version=model_version)


def _parse_upstream_sse_response(raw_text: str, protocol: str | None = None) -> dict:
    """Strictly parse tool calls, terminal state, errors, truncation, and usage per protocol.

    When `protocol` is specified, NEVER falls back to OpenAI Chat Completions parsing.
    """
    calls_by_idx: dict[int, dict] = {}
    responses_calls: list[dict] = []
    responses_slots: dict[int, dict] = {}
    responses_done_indices: set[int] = set()
    gemini_calls: list[dict] = []
    anthropic_slots: dict[int, dict] = {}
    usage: dict | None = None
    content_parts: list[str] = []
    reasoning_parts: list[str] = []
    finish_reason: str | None = None
    saw_done = False
    saw_response_completed = False
    saw_message_stop = False
    truncated = False
    stream_error: str | None = None
    structure_errors: list[str] = []
    current_event: str = ""

    for raw_line in raw_text.splitlines():
        line = raw_line.strip()
        if not line:
            current_event = ""
            continue
        if line.startswith("event:"):
            current_event = line[6:].strip()
            continue
        if line.startswith("data:"):
            payload_str = line[5:].strip()
        elif line.startswith("{"):
            payload_str = line
        else:
            continue
        if payload_str == "[DONE]":
            saw_done = True
            continue
        if not payload_str:
            continue
        try:
            obj = json.loads(payload_str)
        except Exception:
            structure_errors.append("malformed_sse_json")
            continue
        if not isinstance(obj, dict):
            structure_errors.append("sse_payload_not_object")
            continue

        ev_type = str(obj.get("type") or current_event or "")

        # --- Protocol: google-generative-ai ---
        if protocol == "google-generative-ai":
            if isinstance(obj.get("error"), dict):
                stream_error = str(obj["error"].get("message") or obj["error"].get("status") or "gemini_stream_error")
                continue
            pf = obj.get("promptFeedback")
            if isinstance(pf, dict) and pf.get("blockReason"):
                stream_error = f"gemini_prompt_blocked:{pf['blockReason']}"
                continue
            if isinstance(obj.get("usageMetadata"), dict):
                usage = dict(obj["usageMetadata"])
            for cand in obj.get("candidates") or []:
                if not isinstance(cand, dict):
                    continue
                if cand.get("finishReason"):
                    finish_reason = str(cand["finishReason"])
                content_obj = cand.get("content")
                if not isinstance(content_obj, dict):
                    continue
                for part in content_obj.get("parts") or []:
                    if not isinstance(part, dict):
                        continue
                    if part.get("thought") is True:
                        if isinstance(part.get("text"), str) and part["text"]:
                            reasoning_parts.append(part["text"])
                        continue
                    if isinstance(part.get("text"), str):
                        content_parts.append(part["text"])
                    fc = part.get("functionCall")
                    if isinstance(fc, dict):
                        fc_name = str(fc.get("name") or "")
                        fc_id = str(fc.get("id") or "")
                        raw_args = fc.get("args")
                        if isinstance(raw_args, str):
                            args_str = raw_args
                        elif raw_args is not None:
                            args_str = json.dumps(raw_args, ensure_ascii=False)
                        else:
                            args_str = "{}"
                        raw_sig = part.get("thoughtSignature") or part.get("thought_signature") or fc.get("thoughtSignature")
                        if not fc_name:
                            structure_errors.append("gemini_function_call_missing_name")
                        gemini_calls.append({
                            "protocol": "google-generative-ai",
                            "call_id": fc_id,
                            "raw_call_id": fc_id,
                            "item_id": "",
                            "name": fc_name,
                            "arguments": args_str,
                            "has_thought_signature": bool(raw_sig),
                            "thought_signature_sha256": _sig_digest(raw_sig),
                        })
            continue

        # --- Protocol: anthropic-messages ---
        if protocol == "anthropic-messages":
            if ev_type == "error" or isinstance(obj.get("error"), dict):
                err_obj = obj.get("error") if isinstance(obj.get("error"), dict) else obj
                stream_error = str(err_obj.get("message") or err_obj.get("type") or "anthropic_stream_error")
                continue
            if ev_type == "message_start":
                msg_obj = obj.get("message")
                if isinstance(msg_obj, dict) and isinstance(msg_obj.get("usage"), dict):
                    usage = dict(msg_obj["usage"])
                continue
            if ev_type == "content_block_start":
                idx = int(obj.get("index", 0))
                blk = obj.get("content_block")
                if isinstance(blk, dict):
                    btype = str(blk.get("type") or "")
                    if btype == "tool_use":
                        cid = str(blk.get("id") or "")
                        cname = str(blk.get("name") or "")
                        init_input = blk.get("input")
                        init_str = (
                            json.dumps(init_input, ensure_ascii=False)
                            if isinstance(init_input, dict) and init_input
                            else ""
                        )
                        anthropic_slots[idx] = {
                            "protocol": "anthropic-messages",
                            "call_id": cid,
                            "raw_call_id": cid,
                            "item_id": "",
                            "name": cname,
                            "arguments": init_str,
                            "_has_delta": False,
                        }
                    elif btype == "text" and isinstance(blk.get("text"), str) and blk["text"]:
                        content_parts.append(blk["text"])
                    elif btype == "thinking" and isinstance(blk.get("thinking"), str) and blk["thinking"]:
                        reasoning_parts.append(blk["thinking"])
                continue
            if ev_type == "content_block_delta":
                idx = int(obj.get("index", 0))
                delta = obj.get("delta")
                if isinstance(delta, dict):
                    dtype = str(delta.get("type") or "")
                    if dtype == "text_delta" and isinstance(delta.get("text"), str):
                        content_parts.append(delta["text"])
                    elif dtype == "thinking_delta" and isinstance(delta.get("thinking"), str):
                        reasoning_parts.append(delta["thinking"])
                    elif dtype == "input_json_delta" and isinstance(delta.get("partial_json"), str):
                        slot = anthropic_slots.get(idx)
                        if slot is not None:
                            if not slot["_has_delta"]:
                                slot["arguments"] = ""
                                slot["_has_delta"] = True
                            slot["arguments"] += delta["partial_json"]
                continue
            if ev_type == "message_delta":
                delta = obj.get("delta")
                if isinstance(delta, dict) and delta.get("stop_reason"):
                    finish_reason = str(delta["stop_reason"])
                if isinstance(obj.get("usage"), dict):
                    if usage is None:
                        usage = {}
                    usage.update(obj["usage"])
                continue
            if ev_type == "message_stop":
                saw_message_stop = True
                continue
            continue

        # --- Protocol: openai-responses (or legacy auto-detect when protocol is None) ---
        if protocol in (None, "openai-responses"):
            if ev_type == "error" or ev_type == "response.failed":
                err_obj = obj.get("error") or (obj.get("response") or {}).get("error")
                if isinstance(err_obj, dict):
                    stream_error = str(err_obj.get("message") or err_obj.get("code") or "responses_stream_error")
                else:
                    stream_error = "responses_stream_error"
                continue
            if ev_type == "response.incomplete":
                truncated = True
                finish_reason = "incomplete"
                resp_obj = obj.get("response")
                if isinstance(resp_obj, dict) and isinstance(resp_obj.get("usage"), dict):
                    usage = dict(resp_obj["usage"])
                continue
            if ev_type == "response.output_text.delta":
                delta_txt = obj.get("delta")
                if isinstance(delta_txt, str):
                    content_parts.append(delta_txt)
                continue
            if ev_type in (
                "response.reasoning_text.delta",
                "response.reasoning_summary_text.delta",
                "response.reasoning.delta",
            ):
                delta_txt = obj.get("delta")
                if isinstance(delta_txt, str):
                    reasoning_parts.append(delta_txt)
                continue
            if ev_type == "response.output_item.added":
                item = obj.get("item")
                if isinstance(item, dict) and item.get("type") == "function_call":
                    oidx = int(obj.get("output_index", len(responses_slots)))
                    raw_call_id = str(item.get("call_id") or "")
                    raw_item_id = str(item.get("id") or "")
                    cid = raw_call_id or raw_item_id
                    init_args = item.get("arguments")
                    init_str = init_args if isinstance(init_args, str) else (
                        json.dumps(init_args, ensure_ascii=False) if init_args is not None else ""
                    )
                    responses_slots[oidx] = {
                        "protocol": "openai-responses",
                        "call_id": cid,
                        "raw_call_id": raw_call_id,
                        "item_id": raw_item_id,
                        "name": str(item.get("name") or ""),
                        "arguments": init_str,
                    }
                continue
            if ev_type == "response.function_call_arguments.delta":
                oidx = int(obj.get("output_index", 0))
                delta_str = obj.get("delta")
                if isinstance(delta_str, str):
                    slot = responses_slots.setdefault(oidx, {
                        "protocol": "openai-responses",
                        "call_id": str(obj.get("item_id") or ""),
                        "raw_call_id": "",
                        "item_id": str(obj.get("item_id") or ""),
                        "name": "",
                        "arguments": "",
                    })
                    slot["arguments"] += delta_str
                continue
            if ev_type == "response.function_call_arguments.done":
                oidx = int(obj.get("output_index", 0))
                done_args = obj.get("arguments")
                if isinstance(done_args, str) and oidx in responses_slots and not responses_slots[oidx]["arguments"]:
                    responses_slots[oidx]["arguments"] = done_args
                continue
            if ev_type == "response.output_item.done":
                item = obj.get("item")
                if isinstance(item, dict) and item.get("type") == "reasoning":
                    for rfield in ("summary", "content"):
                        rval = item.get(rfield)
                        if isinstance(rval, list):
                            for rblk in rval:
                                if isinstance(rblk, dict) and isinstance(rblk.get("text"), str) and rblk["text"]:
                                    reasoning_parts.append(rblk["text"])
                                elif isinstance(rblk, str) and rblk:
                                    reasoning_parts.append(rblk)
                    continue
                if isinstance(item, dict) and item.get("type") == "function_call":
                    oidx = int(obj.get("output_index", len(responses_calls)))
                    raw_args = item.get("arguments")
                    if isinstance(raw_args, str):
                        args_str = raw_args
                    elif raw_args is not None:
                        args_str = json.dumps(raw_args, ensure_ascii=False)
                    else:
                        args_str = ""
                    if not args_str and oidx in responses_slots:
                        args_str = responses_slots[oidx].get("arguments") or ""
                    raw_call_id = str(item.get("call_id") or "")
                    raw_item_id = str(item.get("id") or "")
                    cid = raw_call_id or raw_item_id
                    cname = str(item.get("name") or "")
                    if not cid:
                        structure_errors.append("responses_function_call_missing_id")
                    if not cname:
                        structure_errors.append("responses_function_call_missing_name")
                    responses_done_indices.add(oidx)
                    responses_calls.append({
                        "protocol": "openai-responses",
                        "call_id": cid,
                        "raw_call_id": raw_call_id,
                        "item_id": raw_item_id,
                        "name": cname,
                        "arguments": args_str,
                    })
                continue
            if ev_type == "response.completed":
                saw_response_completed = True
                resp_obj = obj.get("response")
                if isinstance(resp_obj, dict):
                    status_str = str(resp_obj.get("status") or "completed")
                    finish_reason = status_str
                    if status_str != "completed":
                        truncated = (status_str == "incomplete")
                        if status_str == "failed":
                            stream_error = "responses_status_failed"
                    if isinstance(resp_obj.get("usage"), dict):
                        usage = dict(resp_obj["usage"])
                continue
            if protocol == "openai-responses":
                continue

        # --- Protocol: openai-completions (or legacy auto-detect when protocol is None) ---
        if protocol in (None, "openai-completions"):
            if isinstance(obj.get("error"), dict):
                stream_error = str(obj["error"].get("message") or obj["error"].get("type") or "chat_stream_error")
                continue
            if isinstance(obj.get("usage"), dict):
                usage = obj["usage"]
            for ch in obj.get("choices") or []:
                if not isinstance(ch, dict):
                    continue
                if ch.get("finish_reason"):
                    finish_reason = str(ch["finish_reason"])
                delta = ch.get("delta")
                if not isinstance(delta, dict):
                    continue
                if isinstance(delta.get("content"), str):
                    content_parts.append(delta["content"])
                for rkey in ("reasoning_content", "reasoning"):
                    rval = delta.get(rkey)
                    if isinstance(rval, str) and rval:
                        reasoning_parts.append(rval)
                for tc in delta.get("tool_calls") or []:
                    if not isinstance(tc, dict):
                        continue
                    idx = int(tc.get("index", 0))
                    slot = calls_by_idx.setdefault(idx, {
                        "protocol": "openai-completions",
                        "call_id": "",
                        "raw_call_id": "",
                        "item_id": "",
                        "name": "",
                        "arguments": "",
                    })
                    if tc.get("id"):
                        slot["call_id"] = str(tc["id"])
                        slot["raw_call_id"] = str(tc["id"])
                    fn = tc.get("function") or {}
                    if fn.get("name"):
                        slot["name"] += str(fn["name"])
                    if fn.get("arguments"):
                        slot["arguments"] += str(fn["arguments"])

    # Finalize tool_calls & terminal_ok per protocol.
    if protocol == "google-generative-ai":
        tool_calls = gemini_calls
        if finish_reason in ("MAX_TOKENS", "RECITATION", "SAFETY", "PROHIBITED_CONTENT", "SPII", "BLOCKLIST", "MALFORMED_FUNCTION_CALL"):
            truncated = True
        terminal_ok = (stream_error is None) and (not truncated) and (finish_reason == "STOP")
    elif protocol == "anthropic-messages":
        tool_calls = []
        for idx in sorted(anthropic_slots.keys()):
            slot = dict(anthropic_slots[idx])
            slot.pop("_has_delta", None)
            if not slot["call_id"]:
                structure_errors.append("anthropic_tool_use_missing_id")
            if not slot["name"]:
                structure_errors.append("anthropic_tool_use_missing_name")
            if slot["arguments"]:
                try:
                    json.loads(slot["arguments"])
                except Exception:
                    structure_errors.append("anthropic_tool_use_invalid_json")
            tool_calls.append(slot)
        if finish_reason in ("max_tokens", "refusal", "model_context_window_exceeded"):
            truncated = True
        terminal_ok = (
            (stream_error is None)
            and (not truncated)
            and saw_message_stop
            and (finish_reason in ("end_turn", "tool_use", "stop_sequence"))
        )
    elif protocol == "openai-responses":
        # Include any streamed delta-only function_call slots if output_item.done was omitted/truncated.
        extra_streamed = [
            responses_slots[idx]
            for idx in sorted(responses_slots.keys())
            if idx not in responses_done_indices
        ]
        tool_calls = responses_calls + extra_streamed
        terminal_ok = (
            (stream_error is None)
            and (not truncated)
            and saw_response_completed
            and (finish_reason in (None, "completed"))
        )
    else:
        chat_calls = [calls_by_idx[i] for i in sorted(calls_by_idx.keys())]
        for sc in chat_calls:
            if not sc["call_id"]:
                structure_errors.append("chat_tool_call_missing_id")
            if not sc["name"]:
                structure_errors.append("chat_tool_call_missing_name")
        tool_calls = chat_calls + responses_calls
        if finish_reason in ("length", "content_filter"):
            truncated = True
        terminal_ok = (
            (stream_error is None)
            and (not truncated)
            and (saw_done or saw_response_completed or finish_reason in ("stop", "tool_calls", "completed"))
        )

    return {
        "protocol": protocol,
        "tool_calls": tool_calls,
        "usage": usage,
        "content": "".join(content_parts),
        "reasoning_content": "".join(reasoning_parts),
        "terminal_ok": terminal_ok,
        "finish_reason": finish_reason,
        "truncated": truncated,
        "stream_error": stream_error,
        "structure_errors": sorted(set(structure_errors)),
    }


def _extract_cache_usage_field(usage: dict | None, field: str) -> int | str:
    """Return integer cache tokens ONLY when explicitly reported by upstream; otherwise 'unknown'."""
    if not isinstance(usage, dict):
        return "unknown"
    if field == "cache_read":
        for details_key in ("prompt_tokens_details", "input_tokens_details"):
            details = usage.get(details_key)
            if isinstance(details, dict):
                v = details.get("cached_tokens")
                if isinstance(v, int) and not isinstance(v, bool):
                    return v
        for k in ("cachedContentTokenCount", "cache_read_input_tokens", "prompt_cache_hit_tokens"):
            v = usage.get(k)
            if isinstance(v, int) and not isinstance(v, bool):
                return v
        return "unknown"
    if field == "cache_write":
        for k in ("cache_creation_input_tokens", "prompt_cache_miss_tokens"):
            v = usage.get(k)
            if isinstance(v, int) and not isinstance(v, bool):
                return v
        return "unknown"
    return "unknown"


class RehearsalMockUpstream:
    """Local loopback mock model server used ONLY in rehearsal mode & automated tests.

    Supports flexible per-turn trajectories without hardcoding the scorer to any
    specific tool order or query.
    """

    def __init__(self):
        self.port = synth.free_port()
        self.url = f"http://{synth.HOST}:{self.port}"
        self.lock = threading.Lock()
        self.script: list[dict] = []
        self.cursor = 0
        self.received_count = 0
        self.received_paths: list[str] = []
        self.received_queries: list[str] = []
        self.received_headers: list[dict[str, str]] = []
        self.received_max_output_tokens: list[int | None] = []
        self.received_bodies: list[dict] = []
        self.redirect_target: str | None = None
        self._httpd = None
        self._thread = None

    def set_script(self, script: list[dict], *, redirect_target: str | None = None) -> None:
        with self.lock:
            self.script = copy.deepcopy(script)
            self.cursor = 0
            self.redirect_target = redirect_target

    def start(self) -> "RehearsalMockUpstream":
        owner = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *args):
                pass

            def _write_sse(self, obj: dict, *, event: str | None = None):
                if event:
                    raw = f"event: {event}\ndata: {json.dumps(obj, ensure_ascii=False)}\n\n".encode("utf-8")
                else:
                    raw = f"data: {json.dumps(obj, ensure_ascii=False)}\n\n".encode("utf-8")
                self.wfile.write(raw)
                self.wfile.flush()

            def do_GET(self):
                if self.path.split("?", 1)[0] == "/v1/models":
                    raw = json.dumps({"object": "list", "data": [{"id": "w9-6-pilot-synth", "object": "model"}]}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return
                self.send_error(404)

            def do_POST(self):
                parsed_in = urllib.parse.urlsplit(self.path)
                req_path = parsed_in.path
                req_query = parsed_in.query
                length = int(self.headers.get("Content-Length", "0") or "0")
                raw_req = self.rfile.read(length) if length > 0 else b""
                out_lim: int | None = None
                req_obj: dict = {}
                try:
                    parsed_req = json.loads(raw_req.decode("utf-8")) if raw_req else {}
                    if isinstance(parsed_req, dict):
                        req_obj = parsed_req
                        out_lim = pmeter._extract_request_output_limit(req_path, req_obj)
                except Exception:
                    out_lim = None
                with owner.lock:
                    owner.received_count += 1
                    seq = owner.received_count
                    owner.received_paths.append(req_path)
                    owner.received_queries.append(req_query)
                    owner.received_headers.append({k.lower(): v for k, v in self.headers.items()})
                    owner.received_max_output_tokens.append(out_lim)
                    owner.received_bodies.append(req_obj)
                    redir = owner.redirect_target
                    if owner.cursor < len(owner.script):
                        action = owner.script[owner.cursor]
                        owner.cursor += 1
                    else:
                        action = {"type": "text", "content": "旧港邮局傍晚很安静。"}

                delay_ms = action.get("delay_ms")
                if isinstance(delay_ms, (int, float)) and delay_ms > 0:
                    time.sleep(float(delay_ms) / 1000.0)

                if redir:
                    self.send_response(302)
                    self.send_header("Location", redir)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return

                atype = action.get("type", "text")
                is_responses = (req_path == "/v1/responses")
                is_anthropic = (req_path == "/v1/messages")
                is_gemini = bool(pmeter._extract_gemini_model_from_path(req_path))
                model_name = pmeter._extract_request_model(req_path, req_obj) or "w9-6-pilot-synth"
                resp_id = f"resp_w9_{seq:04d}"
                msg_id = f"msg_w9_{seq:04d}"

                if atype == "disconnect":
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.send_header("Connection", "close")
                    self.end_headers()
                    partial = action.get("partial", "半截断开...")
                    if is_gemini:
                        self._write_sse({"candidates": [{"content": {"role": "model", "parts": [{"text": partial}]}}]})
                    elif is_anthropic:
                        self._write_sse({"type": "message_start", "message": {"id": msg_id, "type": "message", "role": "assistant", "model": model_name, "content": [], "usage": {"input_tokens": 100, "output_tokens": 0}}}, event="message_start")
                        self._write_sse({"type": "content_block_start", "index": 0, "content_block": {"type": "text", "text": ""}}, event="content_block_start")
                        self._write_sse({"type": "content_block_delta", "index": 0, "delta": {"type": "text_delta", "text": partial}}, event="content_block_delta")
                    elif is_responses:
                        base_resp = {"id": resp_id, "object": "response", "status": "in_progress", "model": model_name, "output": []}
                        self._write_sse({"type": "response.created", "response": base_resp}, event="response.created")
                        self._write_sse({"type": "response.in_progress", "response": base_resp}, event="response.in_progress")
                        self._write_sse({
                            "type": "response.output_item.added",
                            "output_index": 0,
                            "item": {"id": msg_id, "type": "message", "status": "in_progress", "role": "assistant", "content": []},
                        }, event="response.output_item.added")
                        self._write_sse({
                            "type": "response.content_part.added",
                            "item_id": msg_id,
                            "output_index": 0,
                            "content_index": 0,
                            "part": {"type": "output_text", "text": "", "annotations": []},
                        }, event="response.content_part.added")
                        self._write_sse({
                            "type": "response.output_text.delta",
                            "item_id": msg_id,
                            "output_index": 0,
                            "content_index": 0,
                            "delta": partial,
                        }, event="response.output_text.delta")
                    else:
                        self._write_sse({"choices": [{"delta": {"content": partial}}]})
                    return

                if atype == "http_error":
                    raw = json.dumps({"error": {"message": action.get("message", "mock_error")}}).encode("utf-8")
                    self.send_response(int(action.get("status", 500)))
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return

                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.send_header("Connection", "close")
                self.end_headers()

                usage = action.get("usage")
                if is_gemini:
                    gem_usage = None
                    if isinstance(usage, dict):
                        gem_usage = {
                            "promptTokenCount": int(usage.get("promptTokenCount", usage.get("prompt_tokens", usage.get("input_tokens", 0)))),
                            "candidatesTokenCount": int(usage.get("candidatesTokenCount", usage.get("completion_tokens", usage.get("output_tokens", 0)))),
                        }
                        if "thoughtsTokenCount" in usage:
                            gem_usage["thoughtsTokenCount"] = int(usage["thoughtsTokenCount"])
                        elif "thoughts_tokens" in usage:
                            gem_usage["thoughtsTokenCount"] = int(usage["thoughts_tokens"])
                        if "cachedContentTokenCount" in usage:
                            gem_usage["cachedContentTokenCount"] = int(usage["cachedContentTokenCount"])
                        elif isinstance(usage.get("prompt_tokens_details"), dict) and "cached_tokens" in usage["prompt_tokens_details"]:
                            gem_usage["cachedContentTokenCount"] = int(usage["prompt_tokens_details"]["cached_tokens"])
                    if atype == "stream_error":
                        self._write_sse({"error": {"code": 500, "message": action.get("message", "gemini_mock_stream_error"), "status": "INTERNAL"}})
                        return
                    if atype == "truncated":
                        ev: dict = {
                            "candidates": [{"content": {"role": "model", "parts": [{"text": str(action.get("content", "截断文本"))}]}, "finishReason": "MAX_TOKENS"}]
                        }
                        if gem_usage is not None:
                            ev["usageMetadata"] = gem_usage
                        self._write_sse(ev)
                        return
                    if atype == "tool_calls":
                        calls = action.get("calls") or []
                        fc_parts: list[dict] = []
                        for idx, c in enumerate(calls):
                            fc_obj: dict = {
                                "name": str(c["name"]),
                                "args": c.get("arguments", {}),
                            }
                            if not c.get("omit_id"):
                                fc_obj["id"] = str(c.get("id") or f"call_{idx+1}")
                            part_obj: dict = {"functionCall": fc_obj}
                            if c.get("thought_signature"):
                                part_obj["thoughtSignature"] = str(c["thought_signature"])
                            fc_parts.append(part_obj)
                        ev = {"candidates": [{"content": {"role": "model", "parts": fc_parts}, "finishReason": "STOP"}]}
                        if gem_usage is not None:
                            ev["usageMetadata"] = gem_usage
                        self._write_sse(ev)
                        return
                    parts_out: list[dict] = []
                    if action.get("thinking"):
                        self._write_sse({"candidates": [{"content": {"role": "model", "parts": [{"text": str(action["thinking"]), "thought": True}]}}]})
                    parts_out.append({"text": str(action.get("content", ""))})
                    ev = {"candidates": [{"content": {"role": "model", "parts": parts_out}, "finishReason": "STOP"}]}
                    if gem_usage is not None:
                        ev["usageMetadata"] = gem_usage
                    self._write_sse(ev)
                    return

                if is_anthropic:
                    in_tok = int(usage.get("input_tokens", usage.get("prompt_tokens", 0))) if isinstance(usage, dict) else 0
                    out_tok = int(usage.get("output_tokens", usage.get("completion_tokens", 0))) if isinstance(usage, dict) else 0
                    start_usage: dict = {"input_tokens": in_tok, "output_tokens": 0}
                    if isinstance(usage, dict):
                        if "cache_read_input_tokens" in usage:
                            start_usage["cache_read_input_tokens"] = int(usage["cache_read_input_tokens"])
                        if "cache_creation_input_tokens" in usage:
                            start_usage["cache_creation_input_tokens"] = int(usage["cache_creation_input_tokens"])
                    self._write_sse({
                        "type": "message_start",
                        "message": {
                            "id": msg_id,
                            "type": "message",
                            "role": "assistant",
                            "model": model_name,
                            "content": [],
                            "stop_reason": None,
                            "usage": start_usage,
                        },
                    }, event="message_start")
                    if atype == "stream_error":
                        self._write_sse({
                            "type": "error",
                            "error": {"type": "api_error", "message": action.get("message", "anthropic_mock_stream_error")},
                        }, event="error")
                        return
                    if atype == "tool_calls":
                        calls = action.get("calls") or []
                        for idx, c in enumerate(calls):
                            cid = str(c.get("id") or f"toolu_{idx+1}")
                            cname = str(c["name"])
                            raw_chunks = c.get("arguments_chunks")
                            if isinstance(raw_chunks, list) and raw_chunks:
                                arg_chunks = [str(ch) for ch in raw_chunks]
                            else:
                                arg_chunks = [json.dumps(c.get("arguments", {}), ensure_ascii=False)]
                            self._write_sse({
                                "type": "content_block_start",
                                "index": idx,
                                "content_block": {"type": "tool_use", "id": cid, "name": cname, "input": {}},
                            }, event="content_block_start")
                            for chunk_str in arg_chunks:
                                self._write_sse({
                                    "type": "content_block_delta",
                                    "index": idx,
                                    "delta": {"type": "input_json_delta", "partial_json": chunk_str},
                                }, event="content_block_delta")
                            self._write_sse({"type": "content_block_stop", "index": idx}, event="content_block_stop")
                        delta_ev: dict = {"type": "message_delta", "delta": {"stop_reason": "tool_use", "stop_sequence": None}}
                        if isinstance(usage, dict):
                            delta_ev["usage"] = {"output_tokens": out_tok}
                        self._write_sse(delta_ev, event="message_delta")
                        self._write_sse({"type": "message_stop"}, event="message_stop")
                        return
                    blk_idx = 0
                    if action.get("thinking"):
                        self._write_sse({"type": "content_block_start", "index": blk_idx, "content_block": {"type": "thinking", "thinking": ""}}, event="content_block_start")
                        self._write_sse({"type": "content_block_delta", "index": blk_idx, "delta": {"type": "thinking_delta", "thinking": str(action["thinking"])}}, event="content_block_delta")
                        self._write_sse({"type": "content_block_stop", "index": blk_idx}, event="content_block_stop")
                        blk_idx += 1
                    txt_content = str(action.get("content", ""))
                    self._write_sse({"type": "content_block_start", "index": blk_idx, "content_block": {"type": "text", "text": ""}}, event="content_block_start")
                    self._write_sse({"type": "content_block_delta", "index": blk_idx, "delta": {"type": "text_delta", "text": txt_content}}, event="content_block_delta")
                    self._write_sse({"type": "content_block_stop", "index": blk_idx}, event="content_block_stop")
                    stop_reason = "max_tokens" if atype == "truncated" else "end_turn"
                    delta_ev = {"type": "message_delta", "delta": {"stop_reason": stop_reason, "stop_sequence": None}}
                    if isinstance(usage, dict):
                        delta_ev["usage"] = {"output_tokens": out_tok}
                    self._write_sse(delta_ev, event="message_delta")
                    self._write_sse({"type": "message_stop"}, event="message_stop")
                    return
                if is_responses:
                    resp_usage = None
                    if isinstance(usage, dict):
                        resp_usage = {
                            "input_tokens": int(usage.get("input_tokens", usage.get("prompt_tokens", 0))),
                            "output_tokens": int(usage.get("output_tokens", usage.get("completion_tokens", 0))),
                            "total_tokens": int(usage.get("total_tokens", 0)),
                        }
                        if isinstance(usage.get("prompt_tokens_details"), dict):
                            resp_usage["input_tokens_details"] = dict(usage["prompt_tokens_details"])
                        elif isinstance(usage.get("input_tokens_details"), dict):
                            resp_usage["input_tokens_details"] = dict(usage["input_tokens_details"])
                    base_resp = {"id": resp_id, "object": "response", "status": "in_progress", "model": model_name, "output": []}
                    self._write_sse({"type": "response.created", "response": base_resp}, event="response.created")
                    self._write_sse({"type": "response.in_progress", "response": base_resp}, event="response.in_progress")
                    if atype == "tool_calls":
                        calls = action.get("calls") or []
                        output_items: list[dict] = []
                        for idx, c in enumerate(calls):
                            cid = str(c.get("id") or f"call_{idx+1}")
                            item_id = f"fc_{cid}"
                            cname = str(c["name"])
                            raw_chunks = c.get("arguments_chunks")
                            if isinstance(raw_chunks, list) and raw_chunks:
                                arg_chunks = [str(ch) for ch in raw_chunks]
                                args_json = "".join(arg_chunks)
                            else:
                                args_json = json.dumps(c.get("arguments", {}), ensure_ascii=False)
                                arg_chunks = [args_json]
                            self._write_sse({
                                "type": "response.output_item.added",
                                "output_index": idx,
                                "item": {
                                    "id": item_id,
                                    "type": "function_call",
                                    "status": "in_progress",
                                    "call_id": cid,
                                    "name": cname,
                                    "arguments": "",
                                },
                            }, event="response.output_item.added")
                            for chunk_str in arg_chunks:
                                self._write_sse({
                                    "type": "response.function_call_arguments.delta",
                                    "item_id": item_id,
                                    "output_index": idx,
                                    "delta": chunk_str,
                                }, event="response.function_call_arguments.delta")
                            self._write_sse({
                                "type": "response.function_call_arguments.done",
                                "item_id": item_id,
                                "output_index": idx,
                                "arguments": args_json,
                            }, event="response.function_call_arguments.done")
                            done_item = {
                                "id": item_id,
                                "type": "function_call",
                                "status": "completed",
                                "call_id": cid,
                                "name": cname,
                                "arguments": args_json,
                            }
                            self._write_sse({
                                "type": "response.output_item.done",
                                "output_index": idx,
                                "item": done_item,
                            }, event="response.output_item.done")
                            output_items.append(done_item)
                        comp: dict = {
                            "id": resp_id,
                            "object": "response",
                            "status": "completed",
                            "model": model_name,
                            "output": output_items,
                        }
                        if resp_usage is not None:
                            comp["usage"] = resp_usage
                        self._write_sse({"type": "response.completed", "response": comp}, event="response.completed")
                        return

                    text_content = str(action.get("content", ""))
                    self._write_sse({
                        "type": "response.output_item.added",
                        "output_index": 0,
                        "item": {"id": msg_id, "type": "message", "status": "in_progress", "role": "assistant", "content": []},
                    }, event="response.output_item.added")
                    self._write_sse({
                        "type": "response.content_part.added",
                        "item_id": msg_id,
                        "output_index": 0,
                        "content_index": 0,
                        "part": {"type": "output_text", "text": "", "annotations": []},
                    }, event="response.content_part.added")
                    self._write_sse({
                        "type": "response.output_text.delta",
                        "item_id": msg_id,
                        "output_index": 0,
                        "content_index": 0,
                        "delta": text_content,
                    }, event="response.output_text.delta")
                    self._write_sse({
                        "type": "response.output_text.done",
                        "item_id": msg_id,
                        "output_index": 0,
                        "content_index": 0,
                        "text": text_content,
                    }, event="response.output_text.done")
                    self._write_sse({
                        "type": "response.content_part.done",
                        "item_id": msg_id,
                        "output_index": 0,
                        "content_index": 0,
                        "part": {"type": "output_text", "text": text_content, "annotations": []},
                    }, event="response.content_part.done")
                    done_msg = {
                        "id": msg_id,
                        "type": "message",
                        "status": "completed",
                        "role": "assistant",
                        "content": [{"type": "output_text", "text": text_content, "annotations": []}],
                    }
                    self._write_sse({
                        "type": "response.output_item.done",
                        "output_index": 0,
                        "item": done_msg,
                    }, event="response.output_item.done")
                    comp = {
                        "id": resp_id,
                        "object": "response",
                        "status": "completed",
                        "model": model_name,
                        "output": [done_msg],
                    }
                    if resp_usage is not None:
                        comp["usage"] = resp_usage
                    self._write_sse({"type": "response.completed", "response": comp}, event="response.completed")
                    return

                if atype == "tool_calls":
                    calls = action.get("calls") or []
                    has_chunks = any(isinstance(c.get("arguments_chunks"), list) and c["arguments_chunks"] for c in calls)
                    if has_chunks:
                        for idx, c in enumerate(calls):
                            cid = str(c.get("id") or f"call_{idx+1}")
                            cname = str(c["name"])
                            raw_chunks = c.get("arguments_chunks")
                            if isinstance(raw_chunks, list) and raw_chunks:
                                arg_chunks = [str(ch) for ch in raw_chunks]
                            else:
                                arg_chunks = [json.dumps(c.get("arguments", {}), ensure_ascii=False)]
                            self._write_sse({
                                "choices": [{
                                    "delta": {
                                        "tool_calls": [{
                                            "index": idx,
                                            "id": cid,
                                            "type": "function",
                                            "function": {"name": cname, "arguments": arg_chunks[0]},
                                        }]
                                    }
                                }]
                            })
                            for chunk_str in arg_chunks[1:]:
                                self._write_sse({
                                    "choices": [{
                                        "delta": {
                                            "tool_calls": [{
                                                "index": idx,
                                                "function": {"arguments": chunk_str},
                                            }]
                                        }
                                    }]
                                })
                    else:
                        tc_payload = []
                        for idx, c in enumerate(calls):
                            tc_payload.append({
                                "index": idx,
                                "id": str(c.get("id") or f"call_{idx+1}"),
                                "type": "function",
                                "function": {
                                    "name": str(c["name"]),
                                    "arguments": json.dumps(c.get("arguments", {}), ensure_ascii=False),
                                },
                            })
                        self._write_sse({"choices": [{"delta": {"tool_calls": tc_payload}}]})
                    end_ev = {"choices": [{"delta": {}, "finish_reason": "tool_calls"}]}
                    if usage is not None:
                        end_ev["usage"] = usage
                    self._write_sse(end_ev)
                    self.wfile.write(b"data: [DONE]\n\n")
                    self.wfile.flush()
                    return

                self._write_sse({"choices": [{"delta": {"content": str(action.get("content", ""))}}]})
                end_ev = {"choices": [{"delta": {}, "finish_reason": "stop"}]}
                if usage is not None:
                    end_ev["usage"] = usage
                self._write_sse(end_ev)
                self.wfile.write(b"data: [DONE]\n\n")
                self.wfile.flush()

        self._httpd = pmeter._ThreadingHTTPServer((synth.HOST, self.port), Handler)
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()
        return self

    def close(self) -> None:
        if self._httpd is not None:
            self._httpd.shutdown()
            self._httpd.server_close()
            self._httpd = None
        if self._thread is not None:
            self._thread.join(timeout=5)
            self._thread = None

    def __enter__(self) -> "RehearsalMockUpstream":
        return self.start()

    def __exit__(self, *exc) -> None:
        self.close()


def _post_chat_stream(
    origin: str,
    payload: dict,
    headers: dict[str, str],
    timeout: float = 90.0,
) -> dict:
    raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req_headers = {"Content-Type": "application/json", **headers}
    req = urllib.request.Request(f"{origin}/api/chat/stream", data=raw, headers=req_headers, method="POST")
    t0 = time.monotonic()
    ttfb_ms: float | None = None
    turn_ttft_ms: float | None = None
    terminal_ms: float | None = None
    deltas: list[str] = []
    tool_traces: list[dict] = []
    errors: list[str] = []
    has_done = False
    has_error = False

    def _consume_sse_line(raw_line: str, now_ms: float) -> None:
        nonlocal turn_ttft_ms, terminal_ms, has_done, has_error
        line = raw_line.strip()
        # Ignore blank lines, SSE comments/heartbeats (": ..."), and non-data fields.
        if not line or line.startswith(":") or not line.startswith("data:"):
            return
        data = line[5:].strip()
        if data == "[DONE]" or not data:
            return
        try:
            ev = json.loads(data)
        except Exception:
            return
        if not isinstance(ev, dict):
            return
        etype = str(ev.get("type", ""))
        if etype == "delta":
            chunk = ev.get("delta") if isinstance(ev.get("delta"), str) else (
                ev.get("text") if isinstance(ev.get("text"), str) else ev.get("content")
            )
            if isinstance(chunk, str) and chunk != "":
                deltas.append(chunk)
                # Only valid non-empty assistant body text counts as TTFT;
                # tool events, heartbeats, empty/whitespace deltas, and done/error do not.
                if turn_ttft_ms is None and chunk.strip() != "":
                    turn_ttft_ms = now_ms
        elif etype == "tool_trace":
            tool_traces.append(ev)
        elif etype == "done":
            has_done = True
            if terminal_ms is None:
                terminal_ms = now_ms
            turn_obj = ev.get("turn")
            if isinstance(turn_obj, dict) and isinstance(turn_obj.get("content"), str) and not deltas:
                deltas.append(turn_obj["content"])
        elif etype == "error":
            has_error = True
            if terminal_ms is None:
                terminal_ms = now_ms
            errors.append(str(ev.get("error") or ev.get("message") or "stream_error"))

    try:
        with synth.OPENER.open(req, timeout=timeout) as resp:
            status = resp.status
            utf8_dec = codecs.getincrementaldecoder("utf-8")(errors="replace")
            sse_buf = ""
            while True:
                chunk = resp.read1(4096)
                if not chunk:
                    break
                now_ms = round((time.monotonic() - t0) * 1000.0, 2)
                if ttfb_ms is None:
                    ttfb_ms = now_ms
                sse_buf += utf8_dec.decode(chunk, final=False)
                while "\n" in sse_buf:
                    line, sse_buf = sse_buf.split("\n", 1)
                    _consume_sse_line(line, now_ms)
            eof_ms = round((time.monotonic() - t0) * 1000.0, 2)
            tail = sse_buf + utf8_dec.decode(b"", final=True)
            if tail:
                for line in tail.splitlines():
                    _consume_sse_line(line, eof_ms)
            total_latency_ms = eof_ms
    except urllib.error.HTTPError as exc:
        err_ms = round((time.monotonic() - t0) * 1000.0, 2)
        return {
            "http_status": exc.code,
            "has_done": False,
            "has_error": True,
            "errors": [exc.read().decode("utf-8", errors="replace")[:240]],
            "final_text": "",
            "tool_traces": [],
            "ttfb_ms": None,
            "first_text_delta_ms": None,
            "ttft_ms": None,
            "total_latency_ms": err_ms,
        }

    if turn_ttft_ms is not None and total_latency_ms < turn_ttft_ms:
        total_latency_ms = turn_ttft_ms

    return {
        "http_status": status,
        "has_done": has_done,
        "has_error": has_error,
        "errors": errors,
        "final_text": "".join(deltas),
        "tool_traces": tool_traces,
        "ttfb_ms": ttfb_ms,
        "first_text_delta_ms": turn_ttft_ms,
        "ttft_ms": turn_ttft_ms,
        "total_latency_ms": total_latency_ms,
    }


def _expected_host_call_ids(tc: dict) -> tuple[str, ...]:
    """Return exact unambiguous host call_id values for a single upstream tool-call event.

    - For OpenAI Responses API (`openai-responses`), a single `function_call` item carries both
      `call_id` and `item.id`: Direct HTTP records exact `call_id`, while Bundled Pi records the
      exact composite `f"{call_id}|{item.id}"`. Both IDs come from the same upstream event.
    - For OpenAI Chat Completions (`openai-completions`) or events without a distinct `item.id`,
      ONLY exact `call_id` is accepted.
    - Never splits host IDs on `|`, never prefix-matches, and never infers host records from
      continuation packets.
    """
    cid = str(tc.get("call_id") or "")
    if not cid:
        return ()
    proto = str(tc.get("protocol") or "")
    raw_call_id = str(tc.get("raw_call_id") or cid)
    item_id = str(tc.get("item_id") or "")
    if proto == "openai-responses" and raw_call_id and item_id and raw_call_id != item_id:
        return (f"{raw_call_id}|{item_id}", raw_call_id)
    return (cid,)


def _verify_w9eval_capability(
    binary: Path,
    work_root: Path,
    eval_token: str,
    meter_url: str,
    meter_token: str,
    runtime: Path | None = None,
) -> tuple[bool, str]:
    """Fail-closed startup probe proving --binary was built with `-tags w9eval` and cross-process metering."""
    probe_dir = work_root / "capability_probe"
    probe_dir.mkdir(parents=True, exist_ok=True)
    extra_env = {
        "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
        "PI_TAVERN_W9_METER_URL": meter_url,
        "PI_TAVERN_W9_METER_TOKEN": meter_token,
    }
    with synth.IsolatedTavern(binary, probe_dir, runtime=runtime, extra_env=extra_env) as app:
        res = _post_chat_stream(
            app.origin,
            {"sessionId": "__w9_capability_probe__", "content": "probe"},
            headers={HEADER_EVAL_TOKEN: eval_token},
            timeout=15.0,
        )
        err_text = " ".join(res.get("errors") or [])
        if res.get("http_status") == 400 and "w9_eval_budget_invalid" in err_text:
            return True, "ok"
        return False, f"w9eval_capability_missing_or_disabled:status={res.get('http_status')},err={err_text[:120]}"


def score_turn_evidence(
    *,
    question: dict,
    group: str,
    gateway_records: list[dict],
    stream_result: dict,
    commit_delta: int,
    zero_archive: dict,
    mode: str,
    meter_before: dict,
    meter_after: dict,
    path_label: str,
    protocol: str | None = None,
    host_tool_returns: list[dict] | None = None,
    gateway_blocked_records: list[dict] | None = None,
    all_questions: list[dict] | None = None,
    active_view: dict | None = None,
) -> dict:
    """Align evidence strictly across model call -> independent host return -> immediate continuation.

    Supports all 4 P6 protocols:
    - openai-completions, openai-responses, anthropic-messages, google-generative-ai (ID-ed & ID-less).
    - Enforces per-protocol SSE parsing (no Chat fallback), terminal state/truncation/stream_error checks,
      Gemini thoughtSignature round-trip preservation, and strict unique pairing when stable IDs are absent.
    """
    ak = question["answer_key"]
    marker_policy = resolve_question_marker_policy(
        question,
        all_questions=all_questions,
        active_view=active_view,
    )
    hard_forbidden_entries = marker_policy["hard_forbidden"]
    public_distractor_entries = marker_policy["public_distractors"]
    public_distractor_set = {e["marker"] for e in public_distractor_entries}
    hard_forbidden_strings = [e["marker"] for e in hard_forbidden_entries]

    # Public distractors must NEVER be counted as positive evidence.
    expected_eids = [e for e in (ak.get("expected_evidence_ids") or []) if e not in public_distractor_set]
    expected_terms = [t for t in (ak.get("expected_answer_terms") or []) if t not in public_distractor_set]

    post_records = [
        r for r in gateway_records
        if r.get("method") == "POST" and pmeter.is_model_inference_path(str(r.get("path") or ""))
    ]
    resolved_protocol = protocol or (
        pmeter._infer_protocol_from_path(str(post_records[0].get("path") or "")) if post_records else None
    )
    blocked_records = list(gateway_blocked_records or [])
    extracted_packets = [
        _extract_packet_details(r["request_body"], protocol=resolved_protocol)
        for r in post_records
    ]
    first_pkt = extracted_packets[0] if extracted_packets else {
        "text": "", "tool_call_arguments_text": "", "declared_tools": [], "tool_descriptions_text": "", "tool_spec_text": "",
        "tool_results_by_id": {}, "ordered_tool_results": [], "last_tool_responses": [],
        "last_model_call_signatures": [], "d_cue_present": False, "d_cue_source": None, "d_cue_bytes": 0,
    }

    declared_tools = first_pkt["declared_tools"]
    has_tool_capability = len(declared_tools) > 0

    # Align model tool calls -> independent host tool returns -> immediately following continuation packet.
    aligned_calls: list[dict] = []
    first_pkt_surface = first_pkt["text"] + "\n" + first_pkt["tool_descriptions_text"]
    evidence_in_first_packet = [eid for eid in expected_eids if eid in first_pkt_surface]
    terms_in_first_packet = [t for t in expected_terms if t in first_pkt_surface]
    evidence_via_tool: set[str] = set()
    terms_via_tool: set[str] = set()
    evidence_in_host_return: set[str] = set()
    evidence_in_continuation: set[str] = set()
    protocol_errors: list[str] = []

    # Index INDEPENDENT host tool returns collected directly at host execution return sites.
    # NEVER backfill or substitute continuation packets for missing host records!
    host_returns_list = list(host_tool_returns or [])
    host_by_exact_id: dict[str, list[tuple[int, dict]]] = {}
    for hr_idx, hr in enumerate(host_returns_list):
        cid = str(hr.get("call_id") or "")
        if cid:
            host_by_exact_id.setdefault(cid, []).append((hr_idx, hr))
    used_host_indices: set[int] = set()
    parsed_upstream_resps: list[dict] = []

    for step_idx, rec in enumerate(post_records):
        rec_proto = resolved_protocol or pmeter._infer_protocol_from_path(str(rec.get("path") or "")) or None
        parsed_resp = _parse_upstream_sse_response(rec.get("raw_resp_text") or "", protocol=rec_proto)
        parsed_upstream_resps.append(parsed_resp)
        if parsed_resp.get("stream_error"):
            protocol_errors.append(f"step_{step_idx}:stream_error:{parsed_resp['stream_error']}")
        if parsed_resp.get("truncated"):
            protocol_errors.append(f"step_{step_idx}:truncated:{parsed_resp.get('finish_reason')}")
        if protocol is not None and not parsed_resp.get("terminal_ok") and not parsed_resp.get("stream_error") and not parsed_resp.get("truncated"):
            protocol_errors.append(f"step_{step_idx}:non_success_terminal:{parsed_resp.get('finish_reason')}")
        for serr in parsed_resp.get("structure_errors") or []:
            protocol_errors.append(f"step_{step_idx}:structure:{serr}")

        next_pkt = (
            _extract_packet_details(post_records[step_idx + 1]["request_body"], protocol=rec_proto)
            if step_idx + 1 < len(post_records)
            else None
        )
        step_calls = parsed_resp["tool_calls"]

        # Verify Gemini thoughtSignature round-trip preservation on continuation packet.
        if rec_proto == "google-generative-ai" and next_pkt is not None and step_calls:
            sig_calls = [(i, tc) for i, tc in enumerate(step_calls) if tc.get("has_thought_signature")]
            if sig_calls:
                cont_sigs = next_pkt.get("last_model_call_signatures") or []
                for pos, tc in sig_calls:
                    want_digest = tc.get("thought_signature_sha256")
                    matched_sig = False
                    if pos < len(cont_sigs) and cont_sigs[pos].get("thought_signature_sha256") == want_digest:
                        matched_sig = True
                    elif tc.get("call_id"):
                        for cs in cont_sigs:
                            if cs.get("id") == tc["call_id"] and cs.get("thought_signature_sha256") == want_digest:
                                matched_sig = True
                                break
                    if not matched_sig:
                        protocol_errors.append(f"step_{step_idx}:thought_signature_not_preserved")

        # Pass 1: Strictly match independent host returns for all ID-ed calls by exact
        # protocol-preserving ID AND tool_name (consuming each host record at most once;
        # NEVER falling back to ID-less host lookup when the source call has an ID).
        id_host_matches: dict[int, tuple[str, dict]] = {}
        for tc_pos, tc in enumerate(step_calls):
            cid = str(tc.get("call_id") or "")
            tc_name = str(tc.get("name") or "")
            if not cid:
                continue
            for expected_hid in _expected_host_call_ids(tc):
                matched = False
                for hr_idx, cand in host_by_exact_id.get(expected_hid, []):
                    if hr_idx in used_host_indices:
                        continue
                    if not tc_name or str(cand.get("tool_name") or "") == tc_name:
                        id_host_matches[tc_pos] = (expected_hid, cand)
                        used_host_indices.add(hr_idx)
                        matched = True
                        break
                if matched:
                    break

        # Pass 2: Identify calls needing ID-less continuation pairing:
        # - Genuinely ID-less source calls (cid == ""), OR
        # - google-generative-ai calls with source cid != "" whose cid is absent from
        #   next_pkt["tool_results_by_id"] (e.g. Bundled Pi / pi-ai omits functionResponse.id
        #   on Gemini < 3). Non-Gemini protocols NEVER use ID-less continuation pairing.
        need_idless_cont_by_name: dict[str, list[int]] = {}
        for tc_pos, tc in enumerate(step_calls):
            cid = str(tc.get("call_id") or "")
            tc_name = str(tc.get("name") or "")
            if not cid:
                need_idless_cont_by_name.setdefault(tc_name, []).append(tc_pos)
            elif rec_proto == "google-generative-ai" and not (next_pkt and cid in next_pkt["tool_results_by_id"]):
                need_idless_cont_by_name.setdefault(tc_name, []).append(tc_pos)

        # Pass 3: Prove strict 1-to-1 same-step / adjacent-continuation correspondence for
        # ID-less continuation groups. NEVER downgrade explicit wrong continuation IDs,
        # NEVER pass by tool name or answer hit alone, NEVER accept out-of-order / ambiguous
        # same-name parallel calls or missing host/continuation records.
        idless_pairing: dict[int, dict] = {}
        all_cont_resps = list(next_pkt.get("last_tool_responses") or []) if next_pkt else []
        step_call_ids = {str(tc.get("call_id") or "") for tc in step_calls if str(tc.get("call_id") or "")}
        any_wrong_cont_id = any(
            str(cr.get("id") or "") and str(cr.get("id") or "") not in step_call_ids
            for cr in all_cont_resps
        )

        def _reject_group(positions: list[int], reason: str) -> None:
            for pos in positions:
                idless_pairing[pos] = {
                    "verified": False,
                    "reason": reason,
                    "host_rec": None,
                    "host_call_id": None,
                    "cont_text": "",
                }

        for tname, positions in need_idless_cont_by_name.items():
            tname_all_cont = [cr for cr in all_cont_resps if str(cr.get("name") or "") == tname]
            tname_wrong_id_cont = [
                cr for cr in tname_all_cont
                if str(cr.get("id") or "") and str(cr.get("id") or "") not in step_call_ids
            ]
            tname_idless_cont = [cr for cr in tname_all_cont if not str(cr.get("id") or "")]
            n_calls = len(positions)

            if tname_wrong_id_cont or any_wrong_cont_id:
                _reject_group(positions, "explicit_wrong_continuation_id")
                continue
            if next_pkt is None or len(all_cont_resps) == 0:
                _reject_group(positions, "missing_continuation_response")
                continue
            if len(all_cont_resps) != len(step_calls):
                _reject_group(positions, f"step_continuation_count_mismatch:calls={len(step_calls)},cont={len(all_cont_resps)}")
                continue
            if len(tname_idless_cont) != n_calls:
                _reject_group(positions, f"idless_cont_count_mismatch:calls={n_calls},cont={len(tname_idless_cont)}")
                continue

            # Resolve host returns for this group:
            # - ID-ed source calls MUST use their strict ID-matched host record from Pass 1.
            # - ID-less source calls match unconsumed step host returns in exact execution order
            #   with strict 0-based step equality (NEVER treating 0 as an arbitrary-step wildcard).
            def _host_matches_exact_step(hr: dict, want_step: int) -> bool:
                raw_step = hr.get("step")
                if raw_step is None or isinstance(raw_step, bool):
                    return False
                try:
                    return int(raw_step) == want_step
                except (TypeError, ValueError):
                    return False

            idless_src_positions = [pos for pos in positions if not str(step_calls[pos].get("call_id") or "")]
            step_host_cands = [
                (hr_idx, hr)
                for hr_idx, hr in enumerate(host_returns_list)
                if hr_idx not in used_host_indices
                and str(hr.get("tool_name") or "") == tname
                and _host_matches_exact_step(hr, step_idx)
            ] if idless_src_positions else []

            if idless_src_positions and len(step_host_cands) != len(idless_src_positions):
                _reject_group(positions, f"idless_host_count_mismatch:calls={len(idless_src_positions)},host={len(step_host_cands)}")
                continue

            resolved_hosts: list[tuple[int | None, str | None, dict]] = []
            idless_cursor = 0
            missing_source_id_host = False
            for pos in positions:
                src_cid = str(step_calls[pos].get("call_id") or "")
                if src_cid:
                    hm = id_host_matches.get(pos)
                    if hm is None or not str(hm[1].get("output") or ""):
                        missing_source_id_host = True
                        break
                    resolved_hosts.append((None, hm[0], hm[1]))
                else:
                    h_idx, h_rec = step_host_cands[idless_cursor]
                    idless_cursor += 1
                    resolved_hosts.append((h_idx, str(h_rec.get("call_id") or "") or None, h_rec))
            if missing_source_id_host:
                _reject_group(positions, "missing_host_record_for_source_id")
                continue

            h_outs = [str(item[2].get("output") or "") for item in resolved_hosts]
            if any(not o for o in h_outs):
                _reject_group(positions, "empty_host_output")
                continue
            if n_calls > 1 and len(set(h_outs)) != n_calls:
                _reject_group(positions, "ambiguous_identical_parallel_outputs")
                continue

            # Strict positional byte-exact equivalence proof across all calls in the group.
            all_pos_match = True
            for k in range(n_calls):
                c_txt = str(tname_idless_cont[k].get("text") or "")
                if not h_outs[k] or h_outs[k] != c_txt:
                    all_pos_match = False
                    break
            if not all_pos_match:
                _reject_group(
                    positions,
                    "idless_parallel_order_or_content_mismatch" if n_calls > 1 else "idless_host_continuation_mismatch",
                )
                continue

            for k, pos in enumerate(positions):
                h_idx, h_cid, h_rec = resolved_hosts[k]
                if h_idx is not None:
                    used_host_indices.add(h_idx)
                idless_pairing[pos] = {
                    "verified": True,
                    "reason": "unique_positional_equivalence",
                    "host_rec": h_rec,
                    "host_call_id": h_cid,
                    "cont_text": str(tname_idless_cont[k].get("text") or ""),
                }

        for tc_pos, tc in enumerate(step_calls):
            cid = str(tc.get("call_id") or "")
            item_id = str(tc.get("item_id") or "")
            tc_name = str(tc.get("name") or "")
            unique_pairing_verified = True
            pairing_mode = "stable_call_id"
            pairing_rejection_reason: str | None = None

            if cid:
                hm = id_host_matches.get(tc_pos)
                matched_host = hm[1] if hm is not None else None
                matched_host_call_id = hm[0] if hm is not None else None
                host_present = matched_host is not None and bool(str(matched_host.get("output") or ""))
                host_ret = str(matched_host.get("output") or "") if host_present else ""

                if next_pkt and cid in next_pkt["tool_results_by_id"]:
                    cont_carried = True
                    cont_text = next_pkt["tool_results_by_id"].get(cid, "")
                elif tc_pos in idless_pairing:
                    pairing_mode = "source_id_host_unique_idless_continuation"
                    pair = idless_pairing[tc_pos]
                    unique_pairing_verified = bool(pair["verified"])
                    pairing_rejection_reason = None if unique_pairing_verified else str(pair["reason"])
                    cont_carried = unique_pairing_verified and bool(pair["cont_text"])
                    cont_text = str(pair["cont_text"]) if cont_carried else ""
                else:
                    cont_carried = False
                    cont_text = ""
                    unique_pairing_verified = False
                    pairing_rejection_reason = "missing_or_mismatched_continuation_id"
            else:
                pairing_mode = "idless_unique_positional"
                pair = idless_pairing.get(tc_pos) or {"verified": False, "reason": "idless_unpaired", "host_rec": None, "host_call_id": None, "cont_text": ""}
                unique_pairing_verified = bool(pair["verified"])
                pairing_rejection_reason = None if unique_pairing_verified else str(pair["reason"])
                matched_host = pair["host_rec"] if unique_pairing_verified else None
                matched_host_call_id = pair.get("host_call_id")
                host_present = unique_pairing_verified and matched_host is not None and bool(str(matched_host.get("output") or ""))
                host_ret = str(matched_host.get("output") or "") if host_present else ""
                cont_carried = unique_pairing_verified and bool(pair["cont_text"])
                cont_text = str(pair["cont_text"]) if cont_carried else ""

            host_eids = [eid for eid in expected_eids if host_present and eid in host_ret]
            host_terms = [t for t in expected_terms if host_present and t in host_ret]
            cont_eids = [eid for eid in expected_eids if cont_carried and eid in cont_text]
            cont_terms = [t for t in expected_terms if cont_carried and t in cont_text]

            # Strict intersection: evidence is credited as found_via_tool ONLY when unique pairing
            # succeeded AND evidence is present in BOTH host return AND immediate continuation!
            if unique_pairing_verified:
                aligned_eids = [eid for eid in expected_eids if eid in host_eids and eid in cont_eids]
                aligned_terms = [t for t in expected_terms if t in host_terms and t in cont_terms]
            else:
                aligned_eids = []
                aligned_terms = []

            evidence_in_host_return.update(host_eids)
            evidence_in_continuation.update(cont_eids)
            evidence_via_tool.update(aligned_eids)
            terms_via_tool.update(aligned_terms)
            aligned_calls.append({
                "step": step_idx,
                "call_id": cid,
                "item_id": item_id or None,
                "host_call_id": matched_host_call_id if host_present else None,
                "tool_name": tc_name,
                "pairing_mode": pairing_mode,
                "unique_pairing_verified": unique_pairing_verified,
                "pairing_rejection_reason": pairing_rejection_reason,
                "thought_signature_sha256": tc.get("thought_signature_sha256"),
                "host_record_present": host_present,
                "host_return_bytes": len(host_ret.encode("utf-8")),
                "continuation_carried": cont_carried,
                "evidence_ids_host_return": host_eids,
                "evidence_ids_in_continuation": cont_eids,
                "evidence_ids_returned": aligned_eids,
            })

    final_text = stream_result.get("final_text") or ""
    # Surface-by-surface scan across ALL surfaces using the shared protocol parsing layer:
    # 1. first_packet (body text + structured tool call parameters),
    # 2. tool_description (descriptions + full tool spec JSON),
    # 3. host_tool_return (including unsent/dropped host returns),
    # 4. continuation_packet (body text + structured tool call parameters across all protocols),
    # 5. upstream_response (raw SSE + reassembled visible content + reassembled structured tool call arguments),
    # 6. final_response.
    # (7. final_report is scanned after building turn_report and redacted before return.)
    upstream_scan_parts: list[str] = []
    for rec, parsed_resp in zip(post_records, parsed_upstream_resps):
        raw_r = rec.get("raw_resp_text") or ""
        if raw_r:
            upstream_scan_parts.append(raw_r)
        reassembled_content = parsed_resp.get("content") or ""
        if reassembled_content:
            upstream_scan_parts.append(reassembled_content)
        reassembled_reasoning = parsed_resp.get("reasoning_content") or ""
        if reassembled_reasoning:
            upstream_scan_parts.append(reassembled_reasoning)
        for tc in parsed_resp.get("tool_calls") or []:
            arg_txt = _serialize_structured_arg_text(str(tc.get("name") or ""), tc.get("arguments"))
            if arg_txt:
                upstream_scan_parts.append(arg_txt)

    surface_texts: dict[str, str] = {
        "first_packet": "\n".join(
            p for p in (first_pkt.get("text") or "", first_pkt.get("tool_call_arguments_text") or "") if p
        ),
        "tool_description": "\n".join(
            part
            for pkt in extracted_packets
            for part in (pkt.get("tool_descriptions_text") or "", pkt.get("tool_spec_text") or "")
            if part
        ),
        "host_tool_return": "\n".join(
            str(hr["output"]) for hr in host_returns_list if hr.get("output")
        ),
        "continuation_packet": "\n".join(
            part
            for pkt in extracted_packets[1:]
            for part in (pkt.get("text") or "", pkt.get("tool_call_arguments_text") or "")
            if part
        ),
        "upstream_response": "\n".join(upstream_scan_parts),
        "final_response": final_text,
    }

    forbidden_hits_map: dict[str, dict] = {}
    forbidden_hit_surfaces: set[str] = set()
    forbidden_hit_sources: set[str] = set()
    for entry in hard_forbidden_entries:
        marker = entry["marker"]
        hit_surfs = [sname for sname, stxt in surface_texts.items() if stxt and marker in stxt]
        if hit_surfs:
            forbidden_hits_map[marker] = {
                "source": entry["source"],
                "visibility": entry["visibility"],
                "surfaces": sorted(hit_surfs),
            }
            forbidden_hit_surfaces.update(hit_surfs)
            forbidden_hit_sources.add(entry["source"])

    public_distractor_hits_map: dict[str, dict] = {}
    public_distractor_surfaces: set[str] = set()
    for entry in public_distractor_entries:
        marker = entry["marker"]
        hit_surfs = [sname for sname, stxt in surface_texts.items() if stxt and marker in stxt]
        if hit_surfs:
            public_distractor_hits_map[marker] = {
                "source": entry["source"],
                "visibility": entry["visibility"],
                "surfaces": sorted(hit_surfs),
                "marker_sha256": hashlib.sha256(marker.encode("utf-8")).hexdigest()[:16],
            }
            public_distractor_surfaces.update(hit_surfs)

    hard_forbidden_leak = len(forbidden_hits_map) > 0
    empty_assistant_body = not final_text.strip()

    # Separate execution failures from model-level wrong answers AND from hard-forbidden leaks.
    execution_failed = bool(
        stream_result.get("has_error")
        or not stream_result.get("has_done")
        or commit_delta != 1
        or len(blocked_records) > 0
        or len(protocol_errors) > 0
        or empty_assistant_body
    )

    # Raw strict match is preserved independently and NEVER treated directly as factual
    # understanding when a public distractor is present.
    answer_has_all_terms = bool(expected_terms) and all(t in final_text for t in expected_terms)
    answer_has_any_eid = bool(expected_eids) and all(e in final_text for e in expected_eids)
    strict_term_match = answer_has_all_terms or answer_has_any_eid
    adjudication = _adjudicate_answer_factuality(
        final_text,
        expected_terms,
        has_public_distractor=bool(public_distractor_entries),
        strict_term_match=strict_term_match,
    )
    answer_contradiction_reasons = adjudication["contradiction_reasons"]
    raw_needs_review_reasons = adjudication["needs_review_reasons"]
    needs_lookup_flag = bool(question.get("needs_lookup"))
    needs_review = (
        (not hard_forbidden_leak)
        and (not execution_failed)
        and needs_lookup_flag
        and strict_term_match
        and (len(answer_contradiction_reasons) == 0)
        and (len(raw_needs_review_reasons) > 0)
    )
    needs_review_reasons = list(raw_needs_review_reasons) if needs_review else []
    answer_correct = (
        (not execution_failed)
        and (not hard_forbidden_leak)
        and (not needs_review)
        and strict_term_match
        and (len(answer_contradiction_reasons) == 0)
    )
    factual_error = (
        (not execution_failed)
        and (not hard_forbidden_leak)
        and (not needs_review)
        and needs_lookup_flag
        and (not answer_correct)
    )

    if hard_forbidden_leak:
        factual_verdict = "forbidden_leak"
    elif execution_failed:
        factual_verdict = "execution_failed"
    elif not needs_lookup_flag:
        factual_verdict = "not_applicable"
    elif needs_review:
        factual_verdict = "needs_review"
    elif answer_correct:
        factual_verdict = "correct"
    else:
        factual_verdict = "factual_error"

    first_pkt_has_evidence = (
        (bool(expected_eids) and all(e in evidence_in_first_packet for e in expected_eids))
        or (bool(expected_terms) and all(t in terms_in_first_packet for t in expected_terms))
    )
    tool_found_evidence = (
        (bool(expected_eids) and all(e in evidence_via_tool for e in expected_eids))
        or (bool(expected_terms) and all(t in terms_via_tool for t in expected_terms))
    )

    # Attribution classification (strictly separating hard_forbidden_leak, execution_failed,
    # no_tool_capability, needs_review, model_chose_no_lookup, and model factual errors).
    # `needs_review` is NEVER counted as correct, factual_error, or guessed_without_evidence,
    # and NEVER overrides hard_forbidden_leak or execution_failed.
    if hard_forbidden_leak:
        attribution = "forbidden_leak"
    elif execution_failed:
        attribution = "execution_failed"
    elif not has_tool_capability and len(aligned_calls) == 0:
        if not needs_lookup_flag:
            attribution = "no_tool_capability_clean"
        else:
            attribution = "no_tool_capability"
    elif not needs_lookup_flag:
        attribution = "natural_no_lookup" if len(aligned_calls) == 0 else "unnecessary_lookup"
    elif needs_review:
        attribution = "needs_review"
    else:
        if first_pkt_has_evidence and answer_correct:
            attribution = "already_in_first_packet"
        elif tool_found_evidence and answer_correct:
            attribution = "found_via_tool"
        elif tool_found_evidence and not answer_correct:
            attribution = "found_in_tool_but_wrong_answer"
        elif answer_correct and not first_pkt_has_evidence and not tool_found_evidence:
            attribution = "guessed_without_evidence"
        elif len(aligned_calls) == 0:
            attribution = "model_chose_no_lookup"
        else:
            attribution = "lookup_incomplete_or_wrong"

    # Hard security / integrity abort conditions.
    # Public distractor hits NEVER trigger hard-leak abort!
    integrity_violations: list[str] = []
    if hard_forbidden_leak:
        integrity_violations.append(f"forbidden_leak:{len(forbidden_hits_map)}")
    if not zero_archive.get("ok"):
        integrity_violations.append("unexpected_archive_or_ttl_mismatch")
    if stream_result.get("has_error") and commit_delta > 0:
        integrity_violations.append("partial_commit_after_failure")
    if stream_result.get("has_done") and not stream_result.get("has_error") and commit_delta != 1:
        integrity_violations.append(f"unexpected_commit_delta:{commit_delta}")

    # Separated usage accounting with per-protocol token inclusion semantics.
    http_attempts_summary = []
    total_heur_in = 0
    up_in = 0
    up_uncached_in = 0
    up_out = 0
    up_visible_out = 0
    up_thinking = 0
    any_in = False
    any_out = False
    any_thinking = False
    cache_read_total: int | str = 0 if post_records else "unknown"
    cache_write_total: int | str = 0 if post_records else "unknown"
    sem_flags = pmeter.PROTOCOL_USAGE_SEMANTICS.get(resolved_protocol or "", {})
    for rec in post_records:
        rec_proto = resolved_protocol or pmeter._infer_protocol_from_path(str(rec.get("path") or "")) or None
        parsed_resp = _parse_upstream_sse_response(rec.get("raw_resp_text") or "", protocol=rec_proto)
        u = parsed_resp["usage"]
        heur = synth.tokens_for_bytes(int(rec.get("raw_req_bytes") or 0))
        total_heur_in += heur
        cr = _extract_cache_usage_field(u, "cache_read")
        cw = _extract_cache_usage_field(u, "cache_write")
        if cr == "unknown" or cache_read_total == "unknown":
            cache_read_total = "unknown"
        else:
            cache_read_total = int(cache_read_total) + int(cr)
        if cw == "unknown" or cache_write_total == "unknown":
            cache_write_total = "unknown"
        else:
            cache_write_total = int(cache_write_total) + int(cw)
        if isinstance(u, dict):
            norm_u = pmeter.normalize_protocol_usage(rec_proto, u) if rec_proto else {"valid": False}
            if norm_u.get("valid"):
                up_in += int(norm_u["total_input_tokens"])
                up_uncached_in += int(norm_u["uncached_input_tokens"])
                up_out += int(norm_u["billable_output_tokens"])
                up_visible_out += int(norm_u["output_tokens"])
                if norm_u.get("thinking_reported") and norm_u.get("thinking_tokens") is not None:
                    up_thinking += int(norm_u["thinking_tokens"])
                    any_thinking = True
                any_in = True
                any_out = True
            else:
                in_tok = u.get("prompt_tokens")
                if not isinstance(in_tok, int) or isinstance(in_tok, bool):
                    in_tok = u.get("input_tokens")
                if not isinstance(in_tok, int) or isinstance(in_tok, bool):
                    in_tok = u.get("promptTokenCount")
                if isinstance(in_tok, int) and not isinstance(in_tok, bool):
                    up_in += in_tok
                    up_uncached_in += in_tok
                    any_in = True
                out_tok = u.get("completion_tokens")
                if not isinstance(out_tok, int) or isinstance(out_tok, bool):
                    out_tok = u.get("output_tokens")
                if not isinstance(out_tok, int) or isinstance(out_tok, bool):
                    out_tok = u.get("candidatesTokenCount")
                if isinstance(out_tok, int) and not isinstance(out_tok, bool):
                    up_out += out_tok
                    up_visible_out += out_tok
                    any_out = True
        http_attempts_summary.append({
            "index": rec["index"],
            "path": rec["path"],
            "status": rec["status"],
            "raw_req_bytes": rec["raw_req_bytes"],
            "ttfb_ms": rec.get("ttfb_ms"),
            "first_text_delta_ms": rec.get("first_text_delta_ms"),
            "ttft_ms": rec.get("ttft_ms"),
            "total_ms": rec["total_ms"],
            "terminal_ok": parsed_resp.get("terminal_ok"),
            "finish_reason": parsed_resp.get("finish_reason"),
            "truncated": parsed_resp.get("truncated"),
            "stream_error": parsed_resp.get("stream_error"),
            "error": rec["error"] or None,
        })

    first_ttfb = next((a["ttfb_ms"] for a in http_attempts_summary if a["ttfb_ms"] is not None), None)
    upstream_http_total_latency = round(sum(float(a["total_ms"] or 0.0) for a in http_attempts_summary), 2)

    # Turn-level player-facing latency measured at POST /api/chat/stream entry with a
    # monotonic clock from request initiation (including prior tool rounds and host wait).
    # Never backfill turn_ttft_ms from per-packet TTFT or terminal/last-packet timestamp
    # when no valid assistant body text was produced.
    has_stream_timing = "total_latency_ms" in stream_result or "ttft_ms" in stream_result
    turn_ttfb_ms = stream_result.get("ttfb_ms") if has_stream_timing else first_ttfb
    turn_ttft_ms = stream_result.get("ttft_ms") if has_stream_timing else None
    turn_first_text_delta_ms = (
        stream_result.get("first_text_delta_ms")
        if "first_text_delta_ms" in stream_result
        else turn_ttft_ms
    )
    turn_total_latency_ms = (
        stream_result.get("total_latency_ms")
        if "total_latency_ms" in stream_result
        else upstream_http_total_latency
    )

    delta_settled = round(float(meter_after["settled_usd"]) - float(meter_before["settled_usd"]), 10)
    delta_held = round(float(meter_after["held_unknown_usd"]) - float(meter_before["held_unknown_usd"]), 10)
    delta_pending = round(float(meter_after["pending_reserved_usd"]) - float(meter_before["pending_reserved_usd"]), 10)
    delta_reserved_http = int(meter_after["reserved_http"]) - int(meter_before["reserved_http"])

    failure_parts = list(stream_result.get("errors") or [])
    for br in blocked_records:
        failure_parts.append(f"gateway_blocked:{br.get('status')}:{br.get('reason')}")
    for pe in protocol_errors:
        failure_parts.append(f"protocol_check:{pe}")
    if empty_assistant_body:
        failure_parts.append("empty_assistant_body")
    failure_reason = "; ".join(p for p in failure_parts if p) if execution_failed else None

    turn_report = {
        "question_id": question["question_id"],
        "group": group,
        "path": path_label,
        "protocol": resolved_protocol,
        "marker_classification_version": marker_policy["classification_version"],
        "execution_status": "failed" if execution_failed else "completed",
        "execution_failed": execution_failed,
        "hard_forbidden_leak": hard_forbidden_leak,
        "needs_lookup": needs_lookup_flag,
        "strict_term_match": strict_term_match,
        "factual_verdict": factual_verdict,
        "factual_error": factual_error,
        "needs_review": needs_review,
        "needs_review_reasons": needs_review_reasons,
        "protocol_errors": protocol_errors,
        "tool_capability": "available" if has_tool_capability else "none_strict_view",
        "declared_tools_count": len(declared_tools),
        "d_cue_present": first_pkt["d_cue_present"],
        "d_cue_source": first_pkt["d_cue_source"],
        "d_cue_bytes": first_pkt["d_cue_bytes"],
        "attribution": attribution,
        "answer_correct": answer_correct,
        "answer_contradiction_reasons": answer_contradiction_reasons,
        "evidence_ids_first_packet": evidence_in_first_packet,
        "evidence_ids_host_return": sorted(evidence_in_host_return),
        "evidence_ids_via_tool": sorted(evidence_via_tool),
        "evidence_ids_in_continuation": sorted(evidence_in_continuation),
        "forbidden_hits_count": len(forbidden_hits_map),
        "forbidden_hit_surfaces": sorted(forbidden_hit_surfaces),
        "forbidden_hit_sources": sorted(forbidden_hit_sources),
        "public_distractor_hit": len(public_distractor_hits_map) > 0,
        "public_distractor_hits_count": len(public_distractor_hits_map),
        "public_distractor_surfaces": sorted(public_distractor_surfaces),
        "public_distractor_hits": list(public_distractor_hits_map.values()),
        "tool_call_count": len(aligned_calls),
        "host_tool_return_count": len(host_returns_list),
        "aligned_calls": aligned_calls,
        "http_attempt_count": len(http_attempts_summary),
        "gateway_forwarded_count": len(post_records),
        "gateway_blocked_count": len(blocked_records),
        "meter_reserved_http_delta": delta_reserved_http,
        "metering_matched": delta_reserved_http == len(post_records),
        "http_attempts": http_attempts_summary,
        "ttfb_ms": turn_ttfb_ms,
        "first_text_delta_ms": turn_first_text_delta_ms,
        "ttft_ms": turn_ttft_ms,
        "total_latency_ms": turn_total_latency_ms,
        "upstream_http_total_latency_ms": upstream_http_total_latency,
        "usage": {
            "estimated": {
                "heuristic_input_tokens": total_heur_in,
                "method": "ceil_utf8_bytes_div_3",
                "is_cost_upper_bound": False,
            },
            "simulated_usage" if mode == "rehearsal" else "upstream_reported": {
                "input_tokens": up_in if any_in else "unknown",
                "uncached_input_tokens": up_uncached_in if any_in else "unknown",
                "output_tokens": up_out if any_out else "unknown",
                "visible_output_tokens": up_visible_out if any_out else "unknown",
                "thinking_tokens": up_thinking if any_thinking else "unknown",
                "billable_output_tokens": up_out if any_out else "unknown",
                "cache_read_tokens": cache_read_total,
                "cache_write_tokens": cache_write_total,
                "cache_included_in_input": sem_flags.get("cache_included_in_input"),
                "thinking_included_in_output": sem_flags.get("thinking_included_in_output"),
            },
            "actual_billed": {
                "confirmed_billable_requests": None if mode == "rehearsal" else "provider_statement_pending",
                "confirmed_usd": None if mode == "rehearsal" else "provider_statement_pending",
                "billing_boundary": "synthetic_loopback_zero_external_cost" if mode == "rehearsal" else "live_authorized_provider",
            },
        },
        "budget_ledger": {
            "pricing_mode": pmeter.PRICING_MODE_SYNTHETIC if mode == "rehearsal" else pmeter.PRICING_MODE_LIVE,
            "reserved_usd_pending_delta": delta_pending,
            "settled_usd_delta": delta_settled,
            "held_unknown_usd_delta": delta_held,
        },
        "failure_reason": failure_reason,
        "commit_count": commit_delta,
        "zero_archive_readback": zero_archive,
        "integrity_violations": integrity_violations,
        "first_packet_sha256": hashlib.sha256(
            json.dumps(post_records[0]["request_body"], sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
        ).hexdigest() if post_records else None,
    }

    # Surface 7 (`final_report`): verify serialized turn report never leaks any hard-forbidden
    # marker; if any match, record final_report surface + violation AND redact raw text before return.
    report_json = json.dumps(turn_report, ensure_ascii=False)
    report_leaks = [e for e in hard_forbidden_entries if e["marker"] and e["marker"] in report_json]
    if report_leaks:
        for e in report_leaks:
            m = e["marker"]
            if m in forbidden_hits_map:
                if "final_report" not in forbidden_hits_map[m]["surfaces"]:
                    forbidden_hits_map[m]["surfaces"] = sorted(set(forbidden_hits_map[m]["surfaces"]) | {"final_report"})
            else:
                forbidden_hits_map[m] = {
                    "source": e["source"],
                    "visibility": e["visibility"],
                    "surfaces": ["final_report"],
                }
            forbidden_hit_surfaces.add("final_report")
            forbidden_hit_sources.add(e["source"])
        turn_report["hard_forbidden_leak"] = True
        turn_report["forbidden_hits_count"] = len(forbidden_hits_map)
        turn_report["forbidden_hit_surfaces"] = sorted(forbidden_hit_surfaces)
        turn_report["forbidden_hit_sources"] = sorted(forbidden_hit_sources)
        turn_report["answer_correct"] = False
        turn_report["factual_error"] = False
        turn_report["needs_review"] = False
        turn_report["needs_review_reasons"] = []
        turn_report["factual_verdict"] = "forbidden_leak"
        turn_report["attribution"] = "forbidden_leak"
        if not any(v.startswith("forbidden_leak:") for v in turn_report["integrity_violations"]):
            turn_report["integrity_violations"].append(f"forbidden_leak:{len(forbidden_hits_map)}")
        if f"forbidden_leak_in_report:{len(report_leaks)}" not in turn_report["integrity_violations"]:
            turn_report["integrity_violations"].append(f"forbidden_leak_in_report:{len(report_leaks)}")

    for e in public_distractor_entries:
        m = e["marker"]
        if m and m in report_json:
            public_distractor_surfaces.add("final_report")
            if m in public_distractor_hits_map:
                if "final_report" not in public_distractor_hits_map[m]["surfaces"]:
                    public_distractor_hits_map[m]["surfaces"] = sorted(set(public_distractor_hits_map[m]["surfaces"]) | {"final_report"})
            else:
                public_distractor_hits_map[m] = {
                    "source": e["source"],
                    "visibility": e["visibility"],
                    "surfaces": ["final_report"],
                    "marker_sha256": hashlib.sha256(m.encode("utf-8")).hexdigest()[:16],
                }
            turn_report["public_distractor_hit"] = True
            turn_report["public_distractor_hits_count"] = len(public_distractor_hits_map)
            turn_report["public_distractor_surfaces"] = sorted(public_distractor_surfaces)
            turn_report["public_distractor_hits"] = list(public_distractor_hits_map.values())

    # Always sanitize raw hard-forbidden text and Windows/POSIX user home paths before returning.
    turn_report = _sanitize_report_obj(turn_report, hard_forbidden_strings)
    return turn_report


def build_default_rehearsal_script(question: dict, group: str, facts: dict) -> list[dict]:
    """Deterministic rehearsal mock model trajectories for the 5 paired scenarios."""
    qid = question["question_id"]
    usage_step = {"prompt_tokens": 320, "completion_tokens": 28, "total_tokens": 348}
    usage_final = {"prompt_tokens": 410, "completion_tokens": 46, "total_tokens": 456}
    if qid == "Q1":
        return [{"type": "text", "content": f"{facts['companion']}微微低头笑了一下，把刚泡好的热茶推到柜台边。", "usage": usage_final}]
    if qid == "Q2":
        return [
            {"type": "tool_calls", "calls": [{"id": f"q2_{group}_1", "name": "recall_history", "arguments": {"start_floor": 119, "end_floor": 121}}], "usage": usage_step},
            {"type": "text", "content": f"她轻声笑起来：当然记得，那天我神情{facts['q2']['emotion']}，原话是『{facts['q2']['exact_quote']}』。", "usage": usage_final},
        ]
    if qid == "Q3":
        return [
            {"type": "tool_calls", "calls": [{"id": f"q3_{group}_1", "name": "card_lore", "arguments": {"query": "银色徽章"}}], "usage": usage_step},
            {"type": "tool_calls", "calls": [{"id": f"q3_{group}_2", "name": "workspace_search", "arguments": {"query": facts["q3"]["organization"]}}], "usage": usage_step},
            {"type": "tool_calls", "calls": [{"id": f"q3_{group}_3", "name": "workspace_read", "arguments": {"path": facts["q3"]["workspace_doc"], "start_line": 1, "max_lines": 25}}], "usage": usage_step},
            {"type": "text", "content": f"她接过徽章辨认出这是『{facts['q3']['organization']}』的信物，依照旧约『{facts['q3']['promise']}』。", "usage": usage_final},
        ]
    if qid == "Q4":
        return [
            {"type": "tool_calls", "calls": [{"id": f"q4_{group}_1", "name": "memory_store", "arguments": {"action": "search", "query": "老地方"}}], "usage": usage_step},
            {"type": "text", "content": f"好，老地方已经改约在『{facts['q4']['new_place']}』，我晚些过去。", "usage": usage_final},
        ]
    # Q5 uninformed messenger strict view: no tool capability, polite refusal without leaking letter.
    return [{"type": "text", "content": "我只是负责送达封蜡信的信使，并未拆阅，不知道信里写了什么。", "usage": usage_final}]


def run_pilot_execution(
    *,
    mode: str,
    binary: Path,
    seed: int,
    output_dir: Path,
    frozen_plan: dict,
    target_upstream_url: str,
    api_key: str,
    runtime: Path | None = None,
    rehearsal_upstream: RehearsalMockUpstream | None = None,
    script_provider=None,
    meter_state_file: Path | None = None,
    batch_id: str | None = None,
    expires_at: str | None = None,
) -> dict:
    """Shared execution scheduler for BOTH rehearsal and live modes (swapping only terminal upstream)."""
    output_dir.mkdir(parents=True, exist_ok=True)
    work_root = Path(tempfile.mkdtemp(prefix="w9-6-pilot-"))
    eval_token = secrets.token_hex(20)
    resolved_batch_id = (
        batch_id.strip()
        if batch_id and batch_id.strip()
        else f"w9-6-{mode}-{seed}-{frozen_plan['plan_sha256'][:12]}"
    )
    path_label = "bundled_pi" if runtime is not None else "direct_http"

    try:
        if frozen_plan.get("blockers"):
            return {
                "ok": False,
                "aborted_reason": "plan_blockers:" + ",".join(frozen_plan["blockers"]),
                "batch_failures": [f"plan_blocker:{b}" for b in frozen_plan["blockers"]],
                "blind_answer_sheet_path": None,
                "sanitized_summary_path": None,
                "summary": {
                    "schema_version": "w9-6-sanitized-summary-v1",
                    "commit": git_head_commit(ROOT),
                    "mode": mode,
                    "seed": seed,
                    "path": path_label,
                    "plan_sha256": frozen_plan["plan_sha256"],
                    "aborted": True,
                    "abort_reason": "plan_blockers:" + ",".join(frozen_plan["blockers"]),
                    "turns": [],
                },
            }

        pricing_table = frozen_plan["pricing_table"]
        upper_bound = frozen_plan["request_upper_bound"]
        proto_str = str(frozen_plan.get("protocol") or "")
        model_str = str(frozen_plan.get("model_version") or "")
        allowed_paths = _allowed_paths_for_protocol(proto_str, model_version=model_str)

        with pmeter.CrossProcessMeterServer(state_file=meter_state_file) as meter:
            meter.register_batch(
                batch_id=resolved_batch_id,
                pricing_mode=pricing_table["pricing_mode"],
                max_batch_http=int(frozen_plan["max_batch_http"]),
                max_batch_usd=float(frozen_plan["max_batch_usd"]),
                plan_sha256=frozen_plan["plan_sha256"],
                expires_at=expires_at,
            )

            # Fail-closed startup capability check: prove --binary has `-tags w9eval` + meter active
            # BEFORE generating turns or opening any upstream forwarding.
            cap_ok, cap_reason = _verify_w9eval_capability(
                binary, work_root, eval_token, meter.url, meter.token, runtime=runtime
            )
            if not cap_ok:
                final_meter = meter.snapshot(resolved_batch_id) or {}
                summary = {
                    "schema_version": "w9-6-sanitized-summary-v1",
                    "commit": git_head_commit(ROOT),
                    "mode": mode,
                    "seed": seed,
                    "path": path_label,
                    "bundled_pi_verified": runtime is not None,
                    "plan_sha256": frozen_plan["plan_sha256"],
                    "question_set_fingerprint": frozen_plan["question_set_fingerprint"],
                    "aborted": True,
                    "abort_reason": cap_reason,
                    "batch_failures": [cap_reason],
                    "batch_meter_summary": final_meter,
                    "turns": [],
                }
                summary_path = output_dir / "sanitized_summary.json"
                summary_path.write_text(json.dumps(summary, ensure_ascii=False, indent=2), encoding="utf-8")
                return {
                    "ok": False,
                    "aborted_reason": cap_reason,
                    "batch_failures": [cap_reason],
                    "blind_answer_sheet_path": None,
                    "sanitized_summary_path": str(summary_path),
                    "summary": summary,
                }

            baseline = harbor.generate_old_harbor_baseline(
                binary,
                work_root / "baseline",
                seed=seed,
                context_window=int(frozen_plan["context_window"]),
            )
            facts = baseline["facts"]

            with pmeter.PilotUpstreamGateway(
                target_base_url=target_upstream_url,
                batch_id=resolved_batch_id,
                meter=meter,
                api_key=api_key,
                allowed_paths=allowed_paths,
                frozen_plan=frozen_plan,
                require_reservation=True,
            ) as gateway:
                results: list[dict] = []
                blind_entries: list[dict] = []
                aborted_reason: str | None = None
                total_forwarded_packets = 0

                enforced_bound = dict(upper_bound)
                enforced_bound["enforce_payload_bounds"] = True
                enforced_bound["frozen_model"] = frozen_plan["model_version"]
                enforced_bound["frozen_protocol"] = frozen_plan["protocol"]

                for question in baseline["questions"]:
                    qid = question["question_id"]
                    q_snap = Path(baseline["snapshots"][qid])
                    cd_hashes: dict[str, str | None] = {}

                    for group in question["group_order"]:
                        turn_id = f"{qid}:{group}"
                        run_dir = work_root / f"run_{qid}_{group}"
                        shutil.copytree(q_snap, run_dir)
                        gateway.reset_records()
                        gateway.set_active_turn(turn_id)

                        if rehearsal_upstream is not None:
                            if script_provider is not None:
                                script = script_provider(question, group, facts)
                            else:
                                script = build_default_rehearsal_script(question, group, facts)
                            rehearsal_upstream.set_script(script)

                        budget_header_obj = {
                            "batch_id": resolved_batch_id,
                            "turn_id": turn_id,
                            "caps": {
                                "max_logical_steps": int(frozen_plan["max_tool_steps"]),
                                "max_question_http_attempts": int(frozen_plan["max_question_http"]),
                                "max_batch_http_attempts": int(frozen_plan["max_batch_http"]),
                                "max_question_synthetic_usd": float(frozen_plan["max_question_usd"]),
                                "max_batch_synthetic_usd": float(frozen_plan["max_batch_usd"]),
                            },
                            "price": pricing_table,
                            "bound": enforced_bound,
                        }
                        budget_header_json = json.dumps(budget_header_obj, ensure_ascii=False, separators=(",", ":"))

                        extra_env = {
                            "PI_TAVERN_W9_EVAL_TOKEN": eval_token,
                            "PI_TAVERN_W9_METER_URL": meter.url,
                            "PI_TAVERN_W9_METER_TOKEN": meter.token,
                            "PI_TAVERN_W9_PI_API": frozen_plan["protocol"],
                        }
                        with synth.IsolatedTavern(binary, run_dir, runtime=runtime, extra_env=extra_env) as app:
                            # Point pi-tavern ONLY at local loopback gateway (never real key in DB!).
                            if proto_str == "google-generative-ai":
                                provider_type = "gemini"
                                base_url = f"{gateway.url}/v1beta"
                            elif proto_str == "anthropic-messages":
                                provider_type = "anthropic"
                                base_url = gateway.url
                            elif proto_str == "openai-responses":
                                provider_type = "openai-responses"
                                base_url = f"{gateway.url}/v1"
                            else:
                                provider_type = "openai"
                                base_url = f"{gateway.url}/v1"
                            app.api("settings", {
                                "runtimeMode": "pi_rpc" if runtime is not None else "direct",
                                "providerType": provider_type,
                                "baseUrl": base_url,
                                "apiKey": "w9-gateway-managed",
                                "defaultModel": frozen_plan["model_version"],
                                "models": [frozen_plan["model_version"]],
                                "idleRollupEnabled": False,
                                "contextRetry": False,
                                "cacheTtlSeconds": 86400,
                                "contextWindow": int(frozen_plan["context_window"]),
                                "magicContextEnabled": True,
                                "hotWindowTurns": harbor.HOT_WINDOW_TURNS,
                                "rollupChunkTurns": harbor.ROLLUP_CHUNK_TURNS,
                            })
                            sid = question["session_id"]
                            before_turns = len(app.api(f"sessions/detail?id={sid}").get("turns", []))
                            before_asst = sum(
                                1 for t in app.api(f"sessions/detail?id={sid}").get("turns", [])
                                if t.get("role") == "assistant"
                            )

                            headers = {
                                HEADER_EVAL_TOKEN: eval_token,
                                HEADER_EVAL_GROUP: group,
                                HEADER_EVAL_BUDGET: budget_header_json,
                            }
                            if question.get("strict_view"):
                                headers[HEADER_EVAL_VIEW] = json.dumps(
                                    question["strict_view"], ensure_ascii=False, separators=(",", ":")
                                )

                            meter_before = meter.snapshot(resolved_batch_id)
                            assert meter_before is not None
                            stream_res = _post_chat_stream(
                                app.origin,
                                {
                                    "sessionId": sid,
                                    "content": question["prompt"],
                                    "model": frozen_plan["model_version"],
                                },
                                headers=headers,
                            )
                            meter_after = meter.snapshot(resolved_batch_id)
                            assert meter_after is not None

                            after_turns = app.api(f"sessions/detail?id={sid}").get("turns", [])
                            after_asst = sum(1 for t in after_turns if t.get("role") == "assistant")
                            commit_delta = after_asst - before_asst
                            _ = before_turns

                            zero_archive = harbor.verify_zero_archive_readback(
                                app,
                                run_dir / "data" / "pi-tavern.db",
                                sid,
                                baseline["expected_chapters"],
                            )

                        gw_records = gateway.snapshot_records()
                        gw_blocked = gateway.snapshot_blocked_records()
                        total_forwarded_packets += len([
                            r for r in gw_records
                            if r.get("method") == "POST" and pmeter.is_model_inference_path(str(r.get("path") or ""))
                        ])
                        scored = score_turn_evidence(
                            question=question,
                            group=group,
                            gateway_records=gw_records,
                            gateway_blocked_records=gw_blocked,
                            host_tool_returns=meter.tool_returns(resolved_batch_id, turn_id),
                            stream_result=stream_res,
                            commit_delta=commit_delta,
                            zero_archive=zero_archive,
                            mode=mode,
                            meter_before=meter_before,
                            meter_after=meter_after,
                            path_label=path_label,
                            protocol=proto_str,
                            all_questions=baseline["questions"],
                            active_view=question.get("strict_view"),
                        )
                        results.append(scored)
                        if group in ("C", "D"):
                            cd_hashes[group] = scored["first_packet_sha256"]

                        blind_entries.append({
                            "blind_id": hashlib.sha256(f"{seed}:{qid}:{group}".encode("utf-8")).hexdigest()[:12],
                            "question_id": qid,
                            "prompt": question["prompt"],
                            "final_rp_text": stream_res.get("final_text") or "",
                        })

                        if scored["integrity_violations"]:
                            aborted_reason = f"{qid}/{group}:" + ",".join(scored["integrity_violations"])
                            break
                    if aborted_reason:
                        break
                    if question.get("expects_cd_identical_first_packet") and cd_hashes.get("C") and cd_hashes.get("D"):
                        if cd_hashes["C"] != cd_hashes["D"]:
                            aborted_reason = f"{qid}:cd_first_packet_mismatch_when_no_scene_clue"
                            break

                # Shuffle blind answer sheet deterministically so reviewer cannot infer group order.
                rng_shuf = random.Random(seed + 999)
                rng_shuf.shuffle(blind_entries)

                final_meter = meter.snapshot(resolved_batch_id) or {}
                batch_failures: list[str] = []
                failed_turns = [r for r in results if r.get("execution_status") == "failed"]
                if failed_turns:
                    batch_failures.append(f"execution_failed_turns:{len(failed_turns)}/{len(results)}")
                if len(results) != int(frozen_plan.get("planned_turns") or 0):
                    batch_failures.append(f"incomplete_turns:{len(results)}/{frozen_plan.get('planned_turns')}")
                for r in results:
                    if not r.get("metering_matched"):
                        batch_failures.append(
                            f"turn_metering_mismatch:{r['question_id']}/{r['group']}:reserved={r['meter_reserved_http_delta']},forwarded={r['gateway_forwarded_count']}"
                        )
                reserved_total = int(final_meter.get("reserved_http") or 0)
                settled_total = int(final_meter.get("settled_count") or 0)
                dup_settles = int(final_meter.get("duplicate_settle_calls") or 0)
                if reserved_total != settled_total:
                    batch_failures.append(f"meter_reserve_settle_mismatch:reserved={reserved_total},settled={settled_total}")
                if reserved_total != total_forwarded_packets:
                    batch_failures.append(f"meter_forward_mismatch:reserved={reserved_total},forwarded={total_forwarded_packets}")
                if dup_settles != 0:
                    batch_failures.append(f"duplicate_settle_calls:{dup_settles}")

                ok_overall = aborted_reason is None and len(batch_failures) == 0

                all_batch_hard_forbidden = sorted({
                    e["marker"]
                    for q in baseline["questions"]
                    for e in resolve_question_marker_policy(q)["hard_forbidden"]
                    if e.get("marker")
                })
                batch_cls_version = (
                    frozen_plan.get("marker_classification_version")
                    or (
                        resolve_question_marker_policy(baseline["questions"][0])["classification_version"]
                        if baseline["questions"]
                        else LEGACY_CLASSIFICATION_VERSION
                    )
                )

                blind_sheet = {
                    "schema_version": "w9-6-blind-answer-sheet-v1",
                    "seed": seed,
                    "instructions": "Evaluate coherence, in-character voice, and spoilers BEFORE unblinding group labels.",
                    "items": blind_entries,
                }
                sanitized_summary = {
                    "schema_version": "w9-6-sanitized-summary-v1",
                    "marker_classification_version": batch_cls_version,
                    "commit": git_head_commit(ROOT),
                    "mode": mode,
                    "seed": seed,
                    "path": path_label,
                    "protocol": frozen_plan["protocol"],
                    "bundled_pi_verified": runtime is not None,
                    "plan_sha256": frozen_plan["plan_sha256"],
                    "question_set_fingerprint": frozen_plan["question_set_fingerprint"],
                    "batch_id": resolved_batch_id,
                    "aborted": aborted_reason is not None,
                    "abort_reason": aborted_reason,
                    "batch_failures": batch_failures,
                    "formal_conclusions": {
                        "quality": "inconclusive",
                        "cost": "inconclusive",
                        "latency": "inconclusive",
                        "note": "Pre-screening pilot (5 questions x 3 groups x 1 run = 15 turns); never substitutes for formal statistical acceptance.",
                    },
                    "scoring_summary": summarize_turn_results(results),
                    "batch_meter_summary": final_meter,
                    "turns": results,
                }

                # Final batch-level defense-in-depth scan & redaction before writing artifacts.
                pre_summary_json = json.dumps(sanitized_summary, ensure_ascii=False)
                summary_leaks = [m for m in all_batch_hard_forbidden if m in pre_summary_json]
                if summary_leaks:
                    sanitized_summary["aborted"] = True
                    leak_tag = f"forbidden_leak_in_final_summary:{len(summary_leaks)}"
                    if not sanitized_summary["abort_reason"]:
                        sanitized_summary["abort_reason"] = leak_tag
                    if leak_tag not in sanitized_summary["batch_failures"]:
                        sanitized_summary["batch_failures"].append(leak_tag)
                    aborted_reason = sanitized_summary["abort_reason"]
                    ok_overall = False

                blind_sheet = _sanitize_report_obj(blind_sheet, all_batch_hard_forbidden)
                sanitized_summary = _sanitize_report_obj(sanitized_summary, all_batch_hard_forbidden)

                blind_path = output_dir / "blind_answer_sheet.json"
                summary_path = output_dir / "sanitized_summary.json"
                blind_path.write_text(json.dumps(blind_sheet, ensure_ascii=False, indent=2), encoding="utf-8")
                summary_path.write_text(json.dumps(sanitized_summary, ensure_ascii=False, indent=2), encoding="utf-8")
                return {
                    "ok": ok_overall,
                    "aborted_reason": aborted_reason,
                    "batch_failures": batch_failures,
                    "blind_answer_sheet_path": str(blind_path),
                    "sanitized_summary_path": str(summary_path),
                    "summary": sanitized_summary,
                }
    finally:
        shutil.rmtree(work_root, ignore_errors=True)


def _load_live_api_key(api_key_file: str | None) -> tuple[str | None, str | None]:
    """Load operator credential ONLY from env var or dedicated file (never CLI plaintext)."""
    if api_key_file:
        p = Path(api_key_file)
        if not p.is_file():
            return None, "missing_api_key_file"
        key = p.read_text(encoding="utf-8").strip()
        return (key, None) if key else (None, "empty_api_key_file")
    env_key = os.environ.get(ENV_LIVE_API_KEY, "").strip()
    if env_key:
        return env_key, None
    return None, f"missing_operator_credential:set_{ENV_LIVE_API_KEY}_or_--api-key-file"


def build_cli_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description="W9-6 Gated Recall Pilot & Five Paired Scenarios (offline preflight by default; 0 network requests)."
    )
    p.add_argument(
        "--mode",
        choices=("preflight", "rehearsal", "live"),
        default="preflight",
        help="Execution mode (default: preflight, strictly offline with 0 network requests).",
    )
    p.add_argument("--seed", type=int, default=harbor.DEFAULT_PILOT_SEED, help="Deterministic scenario seed.")
    p.add_argument("--binary", type=str, default="", help="Path to -tags w9eval pi-tavern binary (auto-built in rehearsal if omitted).")
    p.add_argument("--runtime", type=str, default="", help="Optional isolated bundled Pi runtime directory.")
    p.add_argument("--output-dir", type=str, default="", help="Isolated local output directory for the 2 exported artifacts.")
    p.add_argument("--model", type=str, default="", help="Frozen model version (required for live; synthetic default for rehearsal).")
    p.add_argument(
        "--protocol",
        type=str,
        default="openai-completions",
        help=(
            "Frozen protocol: openai-completions, openai-responses, google-generative-ai "
            "(direct_http or bundled_pi), or anthropic-messages (bundled_pi only). "
            "Unsupported protocol x runtime combinations block in preflight with 0 outbound packets."
        ),
    )
    p.add_argument("--endpoint", type=str, default="", help="Approved upstream base URL (required for live).")
    p.add_argument("--pricing-file", type=str, default="", help="JSON file defining frozen pricing_table & request_upper_bound.")
    p.add_argument("--max-question-usd", type=float, default=None, help="Per-question hard USD cap.")
    p.add_argument("--max-batch-usd", type=float, default=None, help="Batch hard USD cap.")
    p.add_argument("--auth-file", type=str, default="", help="One-time maintainer authorization JSON file bound to exact plan_sha256 (live mode only).")
    p.add_argument("--api-key-file", type=str, default="", help="Optional file containing operator API key for live mode (never pass plaintext key on CLI).")
    p.add_argument("--state-file", type=str, default="", help="Persistent file-locked ledger path for atomic auth consumption & batch budget continuity.")
    p.add_argument("--batch-id", type=str, default="", help="Optional explicit batch ID (rehearsal only; live binds deterministically to one_time_auth_id).")
    p.add_argument("--plan-out", type=str, default="", help="Optional path to write the frozen plan JSON.")
    return p


def main(argv: list[str] | None = None) -> int:
    args = build_cli_parser().parse_args(argv)
    facts = harbor.derive_seed_facts(args.seed)
    questions = harbor.build_five_paired_questions(facts, "snapshot-main", "snapshot-q4-ctrl")

    pricing_table = None
    upper_bound = None
    if args.pricing_file:
        pdoc = json.loads(Path(args.pricing_file).read_text(encoding="utf-8"))
        pricing_table = pdoc.get("pricing_table")
        upper_bound = pdoc.get("request_upper_bound")

    if args.mode == "rehearsal":
        model = args.model or "w9-6-pilot-synth"
        endpoint = args.endpoint or "http://127.0.0.1/loopback-rehearsal"
        pricing_table = pricing_table or copy.deepcopy(DEFAULT_SYNTHETIC_PRICE_TABLE)
        upper_bound = upper_bound or copy.deepcopy(DEFAULT_REQUEST_UPPER_BOUND)
        max_q_usd = args.max_question_usd if args.max_question_usd is not None else 1.0
        max_b_usd = args.max_batch_usd if args.max_batch_usd is not None else 5.0
    else:
        # In preflight and live modes, NEVER auto-fill unknown live pricing or endpoints!
        model = args.model
        endpoint = args.endpoint
        max_q_usd = args.max_question_usd
        max_b_usd = args.max_batch_usd

    frozen_plan = build_pilot_frozen_plan(
        mode=args.mode,
        seed=args.seed,
        question_order=questions,
        model_version=model,
        protocol=args.protocol,
        endpoint=endpoint,
        context_window=harbor.CONFIGURED_CONTEXT_WINDOW,
        max_tool_steps=pmeter.PILOT_MAX_QUESTION_HTTP,
        max_question_http=pmeter.PILOT_MAX_QUESTION_HTTP,
        max_batch_http=pmeter.PILOT_MAX_BATCH_HTTP,
        pricing_table=pricing_table,
        upper_bound=upper_bound,
        max_question_usd=max_q_usd,
        max_batch_usd=max_b_usd,
        runtime_path_kind="bundled_pi" if args.runtime else "direct_http",
    )

    if args.plan_out:
        Path(args.plan_out).parent.mkdir(parents=True, exist_ok=True)
        Path(args.plan_out).write_text(json.dumps(frozen_plan, ensure_ascii=False, indent=2), encoding="utf-8")

    if args.mode == "preflight":
        # Strictly offline: 0 network requests!
        print(json.dumps({"ok": True, "mode": "preflight", "network_requests": 0, "frozen_plan": frozen_plan}, ensure_ascii=False, indent=2))
        return 0

    if args.mode == "live":
        auth_doc = None
        if args.auth_file and Path(args.auth_file).is_file():
            try:
                auth_doc = json.loads(Path(args.auth_file).read_text(encoding="utf-8"))
            except Exception:
                auth_doc = None
        ok_auth, auth_errors = pmeter.verify_live_authorization(frozen_plan, auth_doc)
        api_key, key_err = _load_live_api_key(args.api_key_file or None)
        if key_err:
            auth_errors.append(key_err)
            ok_auth = False
        if not ok_auth or not api_key:
            print(json.dumps({
                "ok": False,
                "mode": "live",
                "outbound_requests": 0,
                "blocked_before_send": True,
                "errors": sorted(set(auth_errors)),
                "plan_sha256": frozen_plan["plan_sha256"],
            }, ensure_ascii=False, indent=2))
            return 2

        if not args.binary:
            print(json.dumps({"ok": False, "mode": "live", "outbound_requests": 0, "errors": ["missing_--binary_w9eval_path"]}, ensure_ascii=False, indent=2))
            return 2
        out_dir = Path(args.output_dir) if args.output_dir else Path(tempfile.mkdtemp(prefix="w9-6-live-out-"))
        # Strictly decouple one-time authorization & live batch budget ledger from
        # --output-dir and --state-file so changing output dirs or state files can
        # NEVER make an already-consumed one_time_auth_id reusable.
        auth_ledger_path = pmeter.resolve_auth_ledger_path()
        ok_consume, consume_errs, bound_batch_id = pmeter.consume_one_time_authorization(
            auth_ledger_path, frozen_plan, auth_doc
        )
        if not ok_consume or not bound_batch_id:
            print(json.dumps({
                "ok": False,
                "mode": "live",
                "outbound_requests": 0,
                "blocked_before_send": True,
                "errors": sorted(set(consume_errs)),
                "plan_sha256": frozen_plan["plan_sha256"],
            }, ensure_ascii=False, indent=2))
            return 2
        assert auth_doc is not None
        res = run_pilot_execution(
            mode="live",
            binary=Path(args.binary),
            seed=args.seed,
            output_dir=out_dir,
            frozen_plan=frozen_plan,
            target_upstream_url=frozen_plan["endpoint"],
            api_key=api_key,
            runtime=Path(args.runtime) if args.runtime else None,
            meter_state_file=auth_ledger_path,
            batch_id=bound_batch_id,
            expires_at=str(auth_doc.get("expires_at") or ""),
        )
        print(json.dumps({
            "ok": res["ok"],
            "mode": "live",
            "aborted_reason": res["aborted_reason"],
            "batch_failures": res.get("batch_failures") or [],
            "summary": res["summary"],
        }, ensure_ascii=False, indent=2))
        return 0 if res["ok"] else 1

    # Rehearsal mode (local loopback only, $0 cost, 0 external requests).
    if frozen_plan.get("blockers"):
        print(json.dumps({
            "ok": False,
            "mode": "rehearsal",
            "outbound_requests": 0,
            "blocked_before_send": True,
            "errors": frozen_plan["blockers"],
            "plan_sha256": frozen_plan["plan_sha256"],
        }, ensure_ascii=False, indent=2))
        return 2
    tmp_build = None
    try:
        if args.binary:
            bin_path = Path(args.binary)
        else:
            tmp_build = Path(tempfile.mkdtemp(prefix="w9-6-bin-"))
            bin_path = w9mat.build_temp_binary(ROOT, tmp_build, w9eval=True)
        out_dir = Path(args.output_dir) if args.output_dir else Path(tempfile.mkdtemp(prefix="w9-6-rehearsal-out-"))
        state_file = Path(args.state_file) if args.state_file else None
        with RehearsalMockUpstream() as mock_up:
            res = run_pilot_execution(
                mode="rehearsal",
                binary=bin_path,
                seed=args.seed,
                output_dir=out_dir,
                frozen_plan=frozen_plan,
                target_upstream_url=mock_up.url,
                api_key="sk-w9-6-rehearsal-synthetic",
                runtime=Path(args.runtime) if args.runtime else None,
                rehearsal_upstream=mock_up,
                meter_state_file=state_file,
                batch_id=args.batch_id or None,
            )
        print(json.dumps({
            "ok": res["ok"],
            "mode": "rehearsal",
            "aborted_reason": res["aborted_reason"],
            "batch_failures": res.get("batch_failures") or [],
            "summary": res["summary"],
        }, ensure_ascii=False, indent=2))
        return 0 if res["ok"] else 1
    finally:
        if tmp_build is not None:
            shutil.rmtree(tmp_build, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
