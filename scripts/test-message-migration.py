#!/usr/bin/env python3
"""Black-box migration regression for legacy turns -> durable message page IDs.

Uses a synthetic isolated data dir and loopback OpenAI-compatible reply server.
The trusted previous exe writes a pre-message-state database (normal chat plus
one regenerate so one floor holds two candidates); a new exe migrates it on
real startup, then switching, regenerate, fork, restart and SQLite integrity are
checked. A pre-upgrade backup is restored to a separate directory, verified by
the old exe, then handed to the new exe. The old exe never opens the upgraded
database. No personal Pi config, real cards, chats, credentials or non-loopback
endpoints are read.
"""
import argparse
import importlib.util
import json
from pathlib import Path
import shutil
import sqlite3
import sys
import tempfile

HERE = Path(__file__).resolve().parent


def load_fixture(name, filename):
    spec = importlib.util.spec_from_file_location(name, HERE / filename)
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


MH = load_fixture("pt_message_migration_fixture", "test-memory-history.py")

CARD_TITLE = "旧局迁移"
OTHER_TITLE = "旧局旁路"
USER_A = "PTMSGMIGUSERA 第一轮合成输入"
USER_B = "PTMSGMIGUSERB 旁路合成输入"
REPLY_A = "PTMSGMIGREPLYA 旧版首候选正文"
REPLY_B = "PTMSGMIGREPLYB 旧版同楼第二候选正文"
REPLY_C = "PTMSGMIGREPLYC 新版重生第三候选正文"
REPLY_OTHER = "PTMSGMIGREPLYOTHER 旁路回复"
LEGACY_TABLES = {"message_candidates", "message_state", "message_format"}

checks = []
facts = {}


def check(name, condition):
    if not condition:
        raise RuntimeError(name)
    checks.append(name)


def db_tables(db):
    return {row[0] for row in db.execute("SELECT name FROM sqlite_master WHERE type='table'")}


def db_integrity(path):
    db = sqlite3.connect(str(path))
    try:
        db.execute("PRAGMA busy_timeout=5000")
        db.execute("PRAGMA wal_checkpoint(TRUNCATE)").fetchone()
        integrity = [row[0] for row in db.execute("PRAGMA integrity_check")]
        foreign = db.execute("PRAGMA foreign_key_check").fetchall()
        return integrity == ["ok"] and not foreign
    finally:
        db.close()


def read_db(path):
    db = sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)
    db.row_factory = sqlite3.Row
    return db


def legacy_rows(db):
    sessions = [tuple(row) for row in db.execute(
        "SELECT id, card_id, title, vars_json, wi_state_json, created_at, updated_at "
        "FROM sessions ORDER BY id")]
    turns = [tuple(row) for row in db.execute(
        "SELECT id, session_id, role, content, state_json, created_at FROM turns ORDER BY id")]
    return sessions, turns


def turn_state(turn):
    raw = turn.get("stateJson") or ""
    return json.loads(raw) if raw else {}


def swipes_of(turn):
    return turn_state(turn).get("swipes") or []


def candidate_map(db, sid):
    return {
        (int(row[0]), int(row[1])): row[2]
        for row in db.execute(
            "SELECT turn_id, slot, candidate_id FROM message_candidates "
            "WHERE session_id=? ORDER BY turn_id, slot", (sid,))
    }


def state_rows(db, sid):
    return [
        (int(row[0]), row[1], int(row[2]), row[3], row[4])
        for row in db.execute(
            "SELECT turn_id, candidate_id, revision, vars_json, init_from "
            "FROM message_state WHERE session_id=? ORDER BY turn_id, candidate_id", (sid,))
    ]


def expected_turn_slots(db, sid):
    return {
        int(row[0]): max(1, len(json.loads(row[1] or "{}").get("swipes") or []))
        for row in db.execute("SELECT id, state_json FROM turns WHERE session_id=?", (sid,))
    }


def assert_migrated_shape(db, sid, label):
    slots = expected_turn_slots(db, sid)
    mapping = candidate_map(db, sid)
    for tid, count in slots.items():
        check(f"{label}_slots_{tid}",
              sorted(slot for (t, slot) in mapping if t == tid) == list(range(count)))
    check(f"{label}_candidate_count", len(mapping) == sum(slots.values()))
    ids = list(mapping.values())
    check(f"{label}_candidate_ids_unique", len(ids) == len(set(ids)) and all(ids))
    return mapping


def launch_chat(lab, payload, terminal="done"):
    raw = MH.http_raw(lab, "chat/stream", payload, timeout=180)
    MH.verify_stream(raw, terminal)


def database_path(root):
    return root / "data" / "pi-tavern.db"


def media_snapshot(db_path):
    db = read_db(db_path)
    try:
        return legacy_rows(db)
    finally:
        db.close()


def create_old_database(previous, root):
    with MH.open_fixture_db(previous, root) as lab, MH.capture_server() as capture:
        MH.configure(lab, "direct", capture.endpoint())
        card = MH.make_card(lab)
        sid = MH.api(lab, "sessions", {
            "cardId": card, "title": CARD_TITLE, "greetingIndex": 0, "ephemeral": False,
        })["session"]["id"]
        capture.answer = REPLY_A
        launch_chat(lab, {"sessionId": sid, "content": USER_A})
        capture.answer = REPLY_B
        launch_chat(lab, {"sessionId": sid, "regenerate": True})

        other = MH.api(lab, "sessions", {
            "cardId": card, "title": OTHER_TITLE, "greetingIndex": 0, "ephemeral": False,
        })["session"]["id"]
        capture.answer = REPLY_OTHER
        launch_chat(lab, {"sessionId": other, "content": USER_B})

        detail = MH.api(lab, "sessions/detail?id=" + sid)
        turns = detail["turns"]
        last = turns[-1]
        state = turn_state(last)
        check("old_session_double_candidates",
              len(turns) == 3 and last["role"] == "assistant"
              and state.get("swipeIndex") == 1
              and [s.get("content") for s in state.get("swipes", [])] == [REPLY_A, REPLY_B])
        check("old_selected_content", last["content"] == REPLY_B)
        other_turns = MH.api(lab, "sessions/detail?id=" + other)["turns"]
        check("old_other_session_reply",
              len(other_turns) == 3 and other_turns[-1]["content"] == REPLY_OTHER)
        facts["legacy_turns"] = len(turns) + len(other_turns)
        facts["legacy_last_turn"] = last["id"]
        facts["legacy_swipes"] = len(state.get("swipes", []))
        return sid, other, last["id"]


def verify_initial_migration(root, backup_path, sid, other):
    db_path = database_path(root)
    check("new_first_start_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        tables = db_tables(db)
        check("message_schema_installed",
              {"message_candidates", "message_state", "message_format"} <= tables)
        check("message_format_version_1",
              [tuple(row) for row in db.execute(
                  "SELECT version FROM message_format ORDER BY version")] == [(1,)])
        mapping = assert_migrated_shape(db, sid, "legacy_main")
        other_map = assert_migrated_shape(db, other, "legacy_other")
        all_ids = list(mapping.values()) + list(other_map.values())
        check("legacy_page_ids_globally_unique",
              len(all_ids) == len(set(all_ids)) and all(all_ids))
        main_last_slots = sorted(slot for (t, slot) in mapping if t == facts["legacy_last_turn"])
        check("legacy_double_candidates_two_pages", main_last_slots == [0, 1])
        states = db.execute("SELECT COUNT(*) FROM message_state").fetchone()[0]
        check("legacy_pages_have_no_message_state", states == 0)
        backup_db = read_db(backup_path)
        try:
            check("legacy_rows_unchanged_by_migration",
                  legacy_rows(db) == legacy_rows(backup_db))
            check("backup_unmigrated_before_upgrade",
                  not (LEGACY_TABLES & db_tables(backup_db)))
        finally:
            backup_db.close()
        facts["legacy_candidates"] = len(all_ids)
        facts["legacy_state_rows"] = states
        return mapping, other_map
    finally:
        db.close()


def run_new_flows(binary, root, sid, other, legacy_mapping, other_mapping):
    db_path = database_path(root)
    with MH.open_fixture_db(binary, root) as lab, MH.capture_server() as capture:
        MH.configure(lab, "direct", capture.endpoint())
        detail = MH.api(lab, "sessions/detail?id=" + sid)
        turns = detail["turns"]
        last_tid = turns[-1]["id"]
        check("migrated_detail_reads_double_candidates",
              len(turns) == 3 and last_tid == facts["legacy_last_turn"]
              and turns[-1]["content"] == REPLY_B
              and [s.get("content") for s in swipes_of(turns[-1])] == [REPLY_A, REPLY_B]
              and turn_state(turns[-1]).get("swipeIndex") == 1)

        switched = MH.api(lab, "turns/swipe", {"id": last_tid, "index": 0})
        check("switch_to_a", switched["turn"]["content"] == REPLY_A)
        switched_back = MH.api(lab, "turns/swipe", {"id": last_tid, "index": 1})
        check("switch_to_b", switched_back["turn"]["content"] == REPLY_B)
        detail = MH.api(lab, "sessions/detail?id=" + sid)
        check("switch_keeps_two_candidates",
              [s.get("content") for s in swipes_of(detail["turns"][-1])] == [REPLY_A, REPLY_B]
              and turn_state(detail["turns"][-1]).get("swipeIndex") == 1)

        capture.answer = REPLY_C
        launch_chat(lab, {"sessionId": sid, "regenerate": True})
        detail = MH.api(lab, "sessions/detail?id=" + sid)
        last = detail["turns"][-1]
        check("regenerate_appends_third_candidate",
              last["content"] == REPLY_C
              and turn_state(last).get("swipeIndex") == 2
              and [s.get("content") for s in swipes_of(last)] == [REPLY_A, REPLY_B, REPLY_C])

        fork = MH.api(lab, "sessions/fork", {
            "sessionId": sid, "upToTurnId": last["id"],
        })
        fork_id = fork["session"]["id"]
        fork_turns = fork.get("turns", [])
        check("fork_copies_all_floors",
              fork_id != sid and len(fork_turns) == len(detail["turns"])
              and [s.get("content") for s in swipes_of(fork_turns[-1])] == [REPLY_A, REPLY_B, REPLY_C]
              and turn_state(fork_turns[-1]).get("swipeIndex") == 2)
        fork_switch = MH.api(lab, "turns/swipe", {"id": fork_turns[-1]["id"], "index": 1})
        check("fork_switches_independently", fork_switch["turn"]["content"] == REPLY_B)
        source_after_fork = MH.api(lab, "sessions/detail?id=" + sid)
        check("fork_does_not_touch_source",
              source_after_fork["turns"][-1]["content"] == REPLY_C
              and turn_state(source_after_fork["turns"][-1]).get("swipeIndex") == 2)

        facts["fork_session"] = fork_id
        facts["fork_last_turn"] = fork_turns[-1]["id"]
        facts["source_last_turn"] = last["id"]

    check("after_flows_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        source_map = assert_migrated_shape(db, sid, "upgraded_main")
        fork_map = assert_migrated_shape(db, fork_id, "upgraded_fork")
        check("legacy_ids_preserved_after_regenerate",
              all(source_map.get(key) == value for key, value in legacy_mapping.items())
              and len(source_map) == len(legacy_mapping) + 1)
        check("other_session_untouched",
              candidate_map(db, other) == other_mapping)
        last_tid = facts["source_last_turn"]
        last_keys = {(last_tid, slot): cid for (t, slot), cid in source_map.items() if t == last_tid}
        old_ids = {last_keys[(last_tid, 0)], last_keys[(last_tid, 1)]}
        new_id = last_keys[(last_tid, 2)]
        check("regenerated_page_id_independent",
              len(old_ids | {new_id}) == 3 and new_id not in old_ids)
        states = state_rows(db, sid)
        check("only_regenerated_page_has_state_row",
              len(states) == 1 and states[0][1] == new_id
              and states[0][2] == 1 and states[0][3] == "{}" and states[0][4] == "append")
        fork_ids = set(fork_map.values())
        check("fork_page_ids_all_fresh_and_disjoint",
              fork_ids.isdisjoint(set(source_map.values()) | set(other_mapping.values()))
              and len(fork_ids) == len(fork_map))
        fork_states = state_rows(db, fork_id)
        fork_last_map = {slot: cid for (t, slot), cid in fork_map.items() if t == facts["fork_last_turn"]}
        check("fork_copies_only_stored_state",
              len(fork_states) == 1 and fork_states[0][1] == fork_last_map[2]
              and fork_states[0][2] == 1 and fork_states[0][4] == "fork")
        facts["source_candidates"] = len(source_map)
        facts["fork_candidates"] = len(fork_map)
        facts["source_state_rows"] = len(states)
        facts["fork_state_rows"] = len(fork_states)
        return source_map, fork_map, states, fork_states
    finally:
        db.close()


def verify_restart(binary, root, sid, fork_id, source_map, fork_map, source_states, fork_states):
    db_path = database_path(root)
    with MH.open_fixture_db(binary, root) as lab:
        source = MH.api(lab, "sessions/detail?id=" + sid)["turns"][-1]
        fork = MH.api(lab, "sessions/detail?id=" + fork_id)["turns"][-1]
        check("restart_keeps_source_selection",
              source["id"] == facts["source_last_turn"]
              and source["content"] == REPLY_C
              and turn_state(source).get("swipeIndex") == 2
              and [s.get("content") for s in swipes_of(source)] == [REPLY_A, REPLY_B, REPLY_C])
        check("restart_keeps_fork_selection",
              fork["id"] == facts["fork_last_turn"]
              and fork["content"] == REPLY_B
              and turn_state(fork).get("swipeIndex") == 1
              and [s.get("content") for s in swipes_of(fork)] == [REPLY_A, REPLY_B, REPLY_C])
    check("restart_integrity", db_integrity(db_path))
    db = read_db(db_path)
    try:
        check("restart_page_ids_stable",
              candidate_map(db, sid) == source_map and candidate_map(db, fork_id) == fork_map)
        check("restart_state_rows_stable",
              state_rows(db, sid) == source_states and state_rows(db, fork_id) == fork_states)
        check("restart_no_message_state_growth",
              db.execute("SELECT COUNT(*) FROM message_state").fetchone()[0]
              == len(source_states) + len(fork_states))
    finally:
        db.close()


def verify_restore_backup(previous, binary, root, backup_dir, sid, other, migrated_source):
    restore_root = root / "restore"
    restore_data = restore_root / "data"
    shutil.copytree(backup_dir, restore_data)
    restored_db = restore_data / "pi-tavern.db"
    check("restored_backup_integrity", db_integrity(restored_db))

    with MH.open_fixture_db(previous, restore_root) as lab:
        listed = {s["id"] for s in MH.api(lab, "sessions")["sessions"]}
        check("old_exe_reads_restored_backup", {sid, other} <= listed)
        detail = MH.api(lab, "sessions/detail?id=" + sid)
        turns = detail["turns"]
        check("old_exe_restored_double_candidates",
              len(turns) == 3 and turns[-1]["content"] == REPLY_B
              and [s.get("content") for s in swipes_of(turns[-1])] == [REPLY_A, REPLY_B]
              and turn_state(turns[-1]).get("swipeIndex") == 1)
        check("old_exe_restored_other_session",
              MH.api(lab, "sessions/detail?id=" + other)["turns"][-1]["content"] == REPLY_OTHER)

    check("old_exe_copy_integrity", db_integrity(restored_db))
    db = read_db(restored_db)
    try:
        check("old_exe_did_not_migrate_copy",
              not (LEGACY_TABLES & db_tables(db)))
        backup_db = read_db(backup_dir / "pi-tavern.db")
        try:
            check("old_exe_did_not_mutate_copy", legacy_rows(db) == legacy_rows(backup_db))
        finally:
            backup_db.close()
    finally:
        db.close()

    with MH.open_fixture_db(binary, restore_root) as lab:
        detail = MH.api(lab, "sessions/detail?id=" + sid)
        turns = detail["turns"]
        check("new_exe_accepts_backup_after_old",
              len(turns) == 3 and turns[-1]["content"] == REPLY_B
              and [s.get("content") for s in swipes_of(turns[-1])] == [REPLY_A, REPLY_B])

    check("restored_new_integrity", db_integrity(restored_db))
    db = read_db(restored_db)
    try:
        backup_db = read_db(backup_dir / "pi-tavern.db")
        try:
            check("restored_legacy_rows_preserved_by_migration",
                  legacy_rows(db) == legacy_rows(backup_db))
        finally:
            backup_db.close()
        restored_map = assert_migrated_shape(db, sid, "restored_main")
        assert_migrated_shape(db, other, "restored_other")
        last_tid = facts["legacy_last_turn"]
        restored_last = {slot: cid for (t, slot), cid in restored_map.items() if t == last_tid}
        check("restored_migration_no_legacy_state",
              db.execute("SELECT COUNT(*) FROM message_state").fetchone()[0] == 0)
        check("restored_migration_page_ids_independent",
              len(restored_last) == 2 and len(set(restored_last.values())) == 2)
        facts["restored_last_page_ids_independent"] = True
    finally:
        db.close()

    with MH.open_fixture_db(binary, restore_root) as lab:
        turns = MH.api(lab, "sessions/detail?id=" + sid)["turns"]
        switched = MH.api(lab, "turns/swipe", {"id": turns[-1]["id"], "index": 0})
        check("restored_migration_switches", switched["turn"]["content"] == REPLY_A)
    check("restored_switch_integrity", db_integrity(restored_db))
    db = read_db(restored_db)
    try:
        check("restored_switch_keeps_no_legacy_state",
              db.execute("SELECT COUNT(*) FROM message_state").fetchone()[0] == 0)
    finally:
        db.close()

    # The upgraded database used by the main flow must stay untouched by the
    # old executable, which only ever saw the pre-upgrade copy above.
    main_db = database_path(root)
    check("main_upgraded_db_still_valid", db_integrity(main_db))
    db = read_db(main_db)
    try:
        check("main_upgraded_db_unchanged_by_restore",
              candidate_map(db, sid) == migrated_source)
    finally:
        db.close()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", default="", help="new pi-tavern exe; builds a temp exe when omitted")
    parser.add_argument("--previous-binary", required=True, help="trusted pre-migration exe")
    args = parser.parse_args()

    previous = Path(args.previous_binary).resolve(strict=True)
    try:
        with MH.resolve_binary(args.binary) as binary, \
                tempfile.TemporaryDirectory(prefix="ptmsg-migration-") as temp:
            check("old_new_binaries_distinct", Path(binary) != previous)
            root = Path(temp)
            sid, other, last_tid = create_old_database(str(previous), root)

            db_path = database_path(root)
            check("old_clean_close_integrity", db_integrity(db_path))
            backup_dir = root / "backup_pre"
            shutil.copytree(root / "data", backup_dir)
            backup_db = read_db(backup_dir / "pi-tavern.db")
            try:
                check("backup_is_unmigrated", not (LEGACY_TABLES & db_tables(backup_db)))
            finally:
                backup_db.close()
            check("backup_integrity", db_integrity(backup_dir / "pi-tavern.db"))
            backup_rows = media_snapshot(backup_dir / "pi-tavern.db")

            with MH.open_fixture_db(binary, root) as lab:
                detail = MH.api(lab, "sessions/detail?id=" + sid)
                check("new_start_reads_old_session",
                      len(detail["turns"]) == 3
                      and detail["turns"][-1]["content"] == REPLY_B)
            legacy_mapping, other_mapping = verify_initial_migration(
                root, backup_dir / "pi-tavern.db", sid, other)
            check("backup_rows_kept_after_first_start",
                  media_snapshot(db_path)[0] == backup_rows[0])

            source_map, fork_map, source_states, fork_states = run_new_flows(
                binary, root, sid, other, legacy_mapping, other_mapping)
            fork_id = facts["fork_session"]
            verify_restart(binary, root, sid, fork_id, source_map, fork_map,
                           source_states, fork_states)
            verify_restore_backup(str(previous), binary, root, backup_dir, sid, other, source_map)

            final_db = read_db(db_path)
            try:
                assert_migrated_shape(final_db, sid, "final_main")
                assert_migrated_shape(final_db, fork_id, "final_fork")
            finally:
                final_db.close()
            check("final_main_db_integrity", db_integrity(db_path))
            facts["restore_verified"] = True
            ok = True
    except Exception as exc:
        print(json.dumps({"ok": False, "checks": checks, "error": type(exc).__name__,
                          "detail": str(exc) if isinstance(exc, RuntimeError) else "",
                          "facts": facts}, ensure_ascii=False, separators=(",", ":")))
        return 1

    print(json.dumps({"ok": ok, "checks": checks, "facts": facts},
                     ensure_ascii=False, separators=(",", ":")))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
