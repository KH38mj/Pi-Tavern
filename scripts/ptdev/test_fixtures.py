import copy
import json
import os
import sys
import time
import unittest
from urllib.parse import parse_qs, urlparse

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import fixtures  # noqa: E402


class FakeAPI:
    def __init__(self):
        self.sessions = {}
        self.turns = {}
        self.events = {}
        self.seq = 0

    def __call__(self, path, data=None, headers=None):
        if path == "sessions":
            self.seq += 1
            sid = "s_%d" % self.seq
            session = {
                "id": sid,
                "cardId": (data or {}).get("cardId", ""),
                "title": (data or {}).get("title", ""),
                "varsJson": "{}",
                "ephemeral": False,
            }
            self.sessions[sid] = session
            self.turns[sid] = []
            self.events[sid] = []
            return {"session": copy.deepcopy(session)}
        if path == "sessions/vars":
            sid = data["sessionId"]
            self.seq += 1
            self.sessions[sid]["varsJson"] = data["varsJson"]
            self.events[sid].append({
                "id": self.seq,
                "sessionId": sid,
                "source": data.get("source") or "manual",
                "afterJson": data["varsJson"],
                "createdAt": 1000 + self.seq,
            })
            return {"ok": True}
        if path == "sessions/turn":
            sid = data["sessionId"]
            self.seq += 1
            turn = {
                "id": self.seq,
                "sessionId": sid,
                "role": data.get("role") or "user",
                "content": data["content"],
                "stateJson": data.get("stateJson", ""),
                "createdAt": 1000 + self.seq,
            }
            self.turns[sid].append(turn)
            return {"turn": copy.deepcopy(turn)}
        if path.startswith("sessions/detail?"):
            sid = parse_qs(urlparse(path).query)["id"][0]
            return {
                "session": copy.deepcopy(self.sessions[sid]),
                "turns": copy.deepcopy(self.turns[sid]),
                "chapters": [],
            }
        if path.startswith("sessions/vars/events?"):
            sid = parse_qs(urlparse(path).query)["sessionId"][0]
            events = list(reversed(self.events[sid]))[:50]
            return {"events": copy.deepcopy(events)}
        raise AssertionError("unexpected API path: " + path)


class RecordingBrowser:
    def __init__(self, click_results=None, js_results=None):
        self.click_results = list(click_results or [True])
        self.js_results = dict(js_results or {})
        self.js_calls = []
        self.until_calls = []
        self.call_calls = []

    def js(self, code):
        self.js_calls.append(code)
        if "thread-item.is-active" in code:
            return self.click_results.pop(0) if self.click_results else True
        if "window.__ptdevReports.seq" in code and "thread-item" not in code:
            return "hud-1"
        if "msgs.forEach" in code:
            return "null"
        if "getBoundingClientRect" in code:
            return json.dumps({"mounted": False, "visible": False})
        if "document.getElementById('varsEditor')" in code:
            return True
        return True

    def until(self, code, description, timeout=15):
        self.until_calls.append((code, description, timeout))
        return True

    def call(self, method, **params):
        self.call_calls.append((method, params))
        return {}


class FakeUI(RecordingBrowser):
    """Simulates the host UI + cafe iframes after a real manual vars apply."""

    def __init__(self, api, fixture):
        super().__init__()
        self.api = api
        self.fixture = fixture
        self.coins = fixtures.CAFE_LIVE_COINS
        self.hud = {
            "syncReceipts": 0,
            "eventReceipts": 0,
            "paintCount": 1,
            "paintedCount": 1,
            "lastSyncCoins": None,
            "lastEventCoins": None,
            "paintedCoins": self.coins,
            "visibleCoins": self.coins,
            "floor": 1,
            "ownFloor": fixtures.CAFE_OWN_FLOOR_COINS,
            "historicalFloor": fixtures.CAFE_HISTORICAL_COINS,
            "error": None,
            "snapshotError": None,
        }
        self.sentinel = {
            "syncReceipts": 0,
            "eventReceipts": 0,
            "lastCoins": None,
            "writes": 0,
            "error": None,
        }
        self.visible = True

    def _report_json(self, code):
        if "m.ptdevSentinel" in code:
            payload = dict(self.sentinel)
            payload.update({"ptdevSentinel": True, "reqId": "hud-1", "kind": "sentinel", "token": self.fixture["token"]})
        elif "m.ptdevHud" in code:
            payload = dict(self.hud)
            payload.update({"ptdevHud": True, "reqId": "hud-1", "kind": "hud", "token": self.fixture["token"]})
        else:
            return "null"
        return json.dumps(payload)

    def js(self, code):
        self.js_calls.append(code)
        if "thread-item.is-active" in code:
            return True
        if "window.__ptdevReports.seq" in code:
            return "hud-1"
        if "msgs.forEach" in code:
            return self._report_json(code)
        if "getBoundingClientRect" in code:
            return json.dumps({"mounted": True, "visible": self.visible, "width": 200, "height": 40, "hidden": False})
        if "document.getElementById('varsEditor')" in code:
            self.coins += fixtures.CAFE_STEP
            for sid, session in self.api.sessions.items():
                variables = json.loads(session["varsJson"])
                variables["stat_data"]["coins"] = self.coins
                self.api("sessions/vars", {
                    "sessionId": sid,
                    "varsJson": json.dumps(variables, ensure_ascii=False),
                    "source": "manual",
                })
            self.hud.update({
                "syncReceipts": self.hud["syncReceipts"] + 1,
                "eventReceipts": self.hud["eventReceipts"] + 1,
                "paintCount": self.hud["paintCount"] + 2,
                "paintedCount": self.hud["paintedCount"] + 1,
                "lastSyncCoins": self.coins,
                "lastEventCoins": self.coins,
                "paintedCoins": self.coins,
                "visibleCoins": self.coins,
            })
            self.sentinel.update({
                "syncReceipts": self.sentinel["syncReceipts"] + 1,
                "eventReceipts": self.sentinel["eventReceipts"] + 1,
                "lastCoins": self.coins,
            })
            return True
        return True

    def until(self, code, description, timeout=15):
        self.until_calls.append((code, description, timeout))
        return True


class FixtureCreationTests(unittest.TestCase):
    def setUp(self):
        self.api = FakeAPI()

    def test_unknown_fixture_rejected(self):
        with self.assertRaises(ValueError):
            fixtures.create(self.api, "unknown")

    def test_cafe_creates_scratch_session_with_hud_and_floor_snapshots(self):
        fixture = fixtures.create(self.api, "cafe")
        self.assertEqual(fixture["name"], "cafe")
        self.assertTrue(fixture["sessionId"])
        turns = self.api.turns[fixture["sessionId"]]
        self.assertEqual(len(turns), 2)
        self.assertIn("```html", turns[1]["content"])
        variables = json.loads(self.api.sessions[fixture["sessionId"]]["varsJson"])
        self.assertEqual(variables["stat_data"]["shop"], fixtures.CAFE_SHOP)
        self.assertIn("PTDev Cafe HUD", turns[1]["content"])
        self.assertIn("PTDev Cafe Sentinel", turns[1]["content"])
        self.assertIn(fixture["marker"], turns[1]["content"])
        self.assertEqual(fixtures._turn_snapshot_coins(turns[0]), fixtures.CAFE_HISTORICAL_COINS)
        self.assertEqual(fixtures._turn_snapshot_coins(turns[1]), fixtures.CAFE_OWN_FLOOR_COINS)
        self.assertEqual(fixtures._coins(variables), fixtures.CAFE_LIVE_COINS)
        self.assertEqual(fixture["snapshots"], {
            "ownFloor": fixtures.CAFE_OWN_FLOOR_COINS,
            "historicalFloor": fixtures.CAFE_HISTORICAL_COINS,
        })

    def test_swipes_creates_three_candidates_with_selected_middle_branch(self):
        fixture = fixtures.create(self.api, "swipes")
        self.assertEqual(fixture["name"], "swipes")
        self.assertEqual(fixture["swipeCount"], 3)
        self.assertEqual(fixture["selectedSwipeIndex"], 1)
        turns = self.api.turns[fixture["sessionId"]]
        self.assertEqual(len(turns), 3)
        state = json.loads(turns[0]["stateJson"])
        self.assertEqual(len(state["swipes"]), 3)
        self.assertEqual(state["swipeIndex"], 1)
        self.assertIn(fixture["swipeMarkers"][1], turns[0]["content"])
        self.assertNotIn(fixture["swipeMarkers"][0], turns[0]["content"])
        self.assertIn(fixture["marker"], turns[-1]["content"])
        variables = json.loads(self.api.sessions[fixture["sessionId"]]["varsJson"])
        self.assertEqual(fixtures._coins(variables), 15)

    def test_long_fixture_has_601_plus_floors_with_last_marker(self):
        fixture = fixtures.create(self.api, "long")
        self.assertGreaterEqual(fixture["turnCount"], 601)
        self.assertEqual(fixture["turnCount"], fixtures.LONG_TURNS)
        turns = self.api.turns[fixture["sessionId"]]
        self.assertEqual(len(turns), fixtures.LONG_TURNS)
        self.assertIn(fixture["marker"], turns[-1]["content"])
        self.assertNotIn(fixture["marker"], turns[0]["content"])
        self.assertEqual(fixture["lastFloor"], fixtures.LONG_TURNS - 1)


class OpenFixtureTests(unittest.TestCase):
    def test_open_fixture_clicks_listed_session_without_reload(self):
        fixture = {"name": "swipes", "title": "ptdev-swipes-x", "marker": "M", "sessionId": "s1"}
        browser = RecordingBrowser([True])
        self.assertIsNone(fixtures.open_fixture(browser, fixture))
        self.assertFalse(any(method == "Page.reload" for method, _ in browser.call_calls))
        self.assertTrue(any("document.querySelector('#messageList')" in code for code, _, _ in browser.until_calls))
        self.assertTrue(any("已就绪" in code for code, _, _ in browser.until_calls))
        descriptions = [desc for _, desc, _ in browser.until_calls]
        self.assertIn("fixture turn marker rendered", descriptions)

    def test_open_fixture_reloads_when_session_not_yet_listed(self):
        fixture = {"name": "cafe", "title": "ptdev-cafe-y", "marker": "M2",
                   "frameTitle": "HUD", "sentinelTitle": "SENT", "sessionId": "s2"}
        browser = RecordingBrowser([False, True])
        fixtures.open_fixture(browser, fixture)
        self.assertTrue(any(method == "Page.reload" for method, _ in browser.call_calls))
        descriptions = [desc for _, desc, _ in browser.until_calls]
        self.assertIn("fixture session listed and selected", descriptions)
        self.assertIn("synthetic panel mounted", descriptions)


class HudObservationTests(unittest.TestCase):
    def setUp(self):
        self.api = FakeAPI()
        self.cafe = fixtures.create(self.api, "cafe")

    def assertSanitized(self, payload):
        serialized = json.dumps(payload, ensure_ascii=False)
        self.assertNotIn(self.cafe["marker"], serialized)
        self.assertNotIn(fixtures.CAFE_SHOP, serialized)
        self.assertNotIn("synthetic live cafe state", serialized)
        self.assertNotIn("```html", serialized)
        self.assertNotIn("document.getElementById", serialized)
        self.assertNotIn('"afterJson"', serialized)
        self.assertNotIn('"beforeJson"', serialized)
        self.assertNotIn('"varsJson"', serialized)
        self.assertTrue(payload["sanitized"])
        self.assertIn("host_internal_dispatch_call", payload["missing_observation_points"])
        self.assertIn("pixel_compositor_paint", payload["missing_observation_points"])

    def test_inspect_hud_reports_missing_frames_as_observation_gaps(self):
        browser = RecordingBrowser()
        result = fixtures.inspect_hud(browser, self.api, self.cafe)
        self.assertIsNone(result["panel"])
        self.assertIsNone(result["sentinel"])
        self.assertIn("hud_panel_report", result["missing_observation_points"])
        self.assertIn("sentinel_sibling_report", result["missing_observation_points"])
        self.assertEqual(result["backend"]["sessionCoins"], fixtures.CAFE_LIVE_COINS)
        self.assertTrue(result["stages"]["backend_committed"]["observed"])
        self.assertFalse(result["stages"]["event_dispatched"]["observed"])
        self.assertFalse(result["stages"]["panel_received"]["observed"])
        self.assertFalse(result["stages"]["visible_repaint"]["observed"])
        self.assertTrue(result["historical_message_scope"]["snapshotsMatchFixture"])
        self.assertTrue(result["historical_message_scope"]["differsFromLiveIsExpected"])
        self.assertSanitized(result)

    def test_inspect_hud_non_cafe_marks_panel_not_applicable(self):
        swipes = fixtures.create(self.api, "swipes")
        result = fixtures.inspect_hud(RecordingBrowser(), self.api, swipes)
        self.assertEqual(result["fixture"], "swipes")
        self.assertIsNone(result["panel"])
        self.assertFalse(result["stages"]["panel_received"]["observed"])
        self.assertEqual(result["backend"]["sessionCoins"], 15)

    def test_exercise_hud_rejects_non_cafe(self):
        swipes = fixtures.create(self.api, "swipes")
        with self.assertRaises(ValueError):
            fixtures.exercise_hud(RecordingBrowser(), self.api, swipes)

    def test_exercise_hud_throws_when_hud_is_unavailable(self):
        browser = RecordingBrowser()
        with self.assertRaises(AssertionError) as ctx:
            fixtures.exercise_hud(browser, self.api, self.cafe)
        self.assertIn("cafe HUD unavailable", str(ctx.exception))
        serialized = json.dumps(fixtures.inspect_hud(browser, self.api, self.cafe), ensure_ascii=False)
        self.assertNotIn(self.cafe["marker"], serialized)

    def test_inspect_hud_observes_initial_visible_paint_and_historical_scope(self):
        browser = FakeUI(self.api, self.cafe)
        result = fixtures.inspect_hud(browser, self.api, self.cafe)
        self.assertTrue(result["frame"]["visible"])
        self.assertEqual(result["panel"]["visibleCoins"], fixtures.CAFE_LIVE_COINS)
        self.assertEqual(result["panel"]["paintedCoins"], fixtures.CAFE_LIVE_COINS)
        self.assertTrue(result["stages"]["visible_repaint"]["observed"])
        self.assertFalse(result["stages"]["event_dispatched"]["observed"])
        scope = result["historical_message_scope"]
        self.assertEqual(scope["ownFloorSnapshotCoins"], fixtures.CAFE_OWN_FLOOR_COINS)
        self.assertEqual(scope["historicalFloorSnapshotCoins"], fixtures.CAFE_HISTORICAL_COINS)
        self.assertTrue(scope["snapshotsMatchFixture"])
        self.assertNotIn("hud_panel_report", result["missing_observation_points"])
        self.assertNotIn("sentinel_sibling_report", result["missing_observation_points"])
        self.assertSanitized(result)

    def test_exercise_hud_verifies_all_stages_after_real_manual_apply(self):
        browser = FakeUI(self.api, self.cafe)
        result = fixtures.exercise_hud(browser, self.api, self.cafe)
        target = fixtures.CAFE_LIVE_COINS + fixtures.CAFE_STEP
        self.assertTrue(result["ok"])
        self.assertEqual(result["baseline"]["targetCoins"], target)
        for stage in ("backend_committed", "event_dispatched", "panel_received", "visible_repaint"):
            self.assertTrue(result["stages"][stage]["observed"], stage)
        self.assertEqual(result["stages"]["backend_committed"]["evidence"]["toCoins"], target)
        self.assertEqual(result["stages"]["event_dispatched"]["evidence"]["syncReceiptDelta"], 1)
        self.assertEqual(result["stages"]["panel_received"]["evidence"]["syncReceiptDelta"], 1)
        self.assertEqual(result["stages"]["panel_received"]["evidence"]["eventReceiptDelta"], 1)
        self.assertEqual(result["stages"]["visible_repaint"]["evidence"]["domTextCoins"], target)
        self.assertEqual(result["stages"]["visible_repaint"]["evidence"]["rafPaintedCoins"], target)
        scope = result["historical_message_scope"]
        self.assertTrue(scope["snapshotsUnchangedByLiveEdit"])
        self.assertEqual(scope["ownFloorSnapshotCoins"], fixtures.CAFE_OWN_FLOOR_COINS)
        self.assertEqual(scope["historicalFloorSnapshotCoins"], fixtures.CAFE_HISTORICAL_COINS)
        self.assertEqual(scope["liveCoinsAfter"], target)
        self.assertTrue(result["sentinelNoWrites"])
        self.assertSanitized(result)


if __name__ == "__main__":
    unittest.main()
