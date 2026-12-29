#!/usr/bin/env python3
"""Regression tests for scripts/check_http_api.py (stdlib unittest)."""
from __future__ import annotations

import copy
import importlib.util
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts/check_http_api.py"
SPEC = ROOT / "docs/devtools/http-api.json"
DOC = ROOT / "docs/devtools/HTTP_API.md"
SOURCE = ROOT / "internal/webui/server.go"

spec_loader = importlib.util.spec_from_file_location("check_http_api", SCRIPT)
checker = importlib.util.module_from_spec(spec_loader)
spec_loader.loader.exec_module(checker)


class HttpApiCheckerTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.go_routes, _static, cls.parse_issues = checker.parse_go_routes(SOURCE.read_text(encoding="utf-8"))
        cls.spec = json.loads(SPEC.read_text(encoding="utf-8"))
        cls.doc = DOC.read_text(encoding="utf-8")

    def test_real_spec_and_doc_pass(self):
        self.assertEqual(self.parse_issues, [])
        self.assertEqual(len(self.go_routes), 83)
        self.assertEqual(checker.validate_spec(self.spec, self.go_routes, self.doc), [])

    def _message_state_route(self):
        route = next(
            (r for r in self.spec["routes"]
             if r["method"] == "POST" and r["path"] == "/api/sessions/message-state"),
            None,
        )
        self.assertIsNotNone(route, "POST /api/sessions/message-state 未登记")
        return route

    def test_message_state_route_contract(self):
        route = self._message_state_route()
        self.assertEqual(route["group"], "会话")
        self.assertTrue(route["mutating"])
        self.assertEqual(route["success"]["status"], 200)
        self.assertIn("application/json", route["success"]["contentType"])
        fields = set(route["success"]["fields"])
        for field in ("ok", "grantId", "expiresAt", "page", "frameHandle", "receipt"):
            self.assertIn(field, fields)
        params = {(p["in"], p["name"]): p for p in route["params"]}
        header = params.get(("header", "X-PT-Operator"))
        self.assertIsNotNone(header, "缺少 X-PT-Operator 请求头参数")
        self.assertTrue(header["required"])
        self.assertIn("桌面", header["description"])
        self.assertIn("Web/LAN", header["description"])
        action = params.get(("body", "action"))
        self.assertIsNotNone(action)
        self.assertTrue(action["required"])
        for value in ("grant", "bind", "write", "revoke"):
            self.assertIn(value, action["description"])
        for name in ("sessionId", "sourceVersion", "turnId", "grantId", "frameHandle", "write"):
            self.assertIn(("body", name), params, f"缺少 body 参数 {name}")
        self.assertIn("MessageWrite", params[("body", "write")]["description"])
        errors = {(e["status"], e["error"]) for e in route["errors"]}
        expected = {
            (400, "invalid_shape"),
            (403, "denied"),
            (409, "stale_target"),
            (409, "revision_conflict"),
            (409, "operation_conflict"),
            (409, "needs_fork"),
            (409, "init_required"),
            (500, "unavailable"),
        }
        self.assertEqual(errors, expected)
        self.assertIn("`POST /api/sessions/message-state`", self.doc)
        for marker in ("X-PT-Operator", "invalid_shape", "revision_conflict", "needs_fork", "init_required", "unavailable"):
            self.assertIn(marker, self.doc)

    def _world_route(self):
        route = next(
            (r for r in self.spec["routes"]
             if r["method"] == "POST" and r["path"] == "/api/sessions/world"),
            None,
        )
        self.assertIsNotNone(route, "POST /api/sessions/world 未登记")
        return route

    def test_world_route_contract(self):
        route = self._world_route()
        self.assertEqual(route["group"], "会话")
        self.assertTrue(route["mutating"])
        self.assertEqual(route["success"]["status"], 200)
        self.assertIn("application/json", route["success"]["contentType"])
        self.assertEqual(
            set(route["success"]["fields"]),
            {"sessionId", "scope", "minute", "version", "jobs", "items", "recent"},
        )
        params = {(p["in"], p["name"]): p for p in route["params"]}
        header = params.get(("header", "X-PT-Operator"))
        self.assertIsNotNone(header, "缺少 X-PT-Operator 请求头参数")
        self.assertTrue(header["required"])
        for marker in ("桌面", "Web/LAN", "同源", "脚本"):
            self.assertIn(marker, header["description"])
        body_names = {name for loc, name in params if loc == "body"}
        self.assertEqual(body_names, {"action", "sessionId", "scope", "rule", "subject", "amount"})
        action = params.get(("body", "action"))
        self.assertIsNotNone(action)
        self.assertTrue(action["required"])
        for value in ("status", "apply", "无其他"):
            self.assertIn(value, action["description"])
        description = "\n".join(p["description"] for p in route["params"])
        for marker in ("clock.advance", "letter.left", "letter.returned", "task.scheduled",
                       "task.cancelled", "item.changed", "1..525600", "-1000000..1000000",
                       "非零", "1..48", "''", "scope", "版本", "重传"):
            self.assertIn(marker, description)
        notes = route.get("notes", "") + "\n" + "\n".join(route["sideEffects"])
        for marker in ("id", "dueAt", "status", "count", "rule", "subject", "minute",
                       "amount", "letter.delivered", "12", "安全整数", "操作号", "候选"):
            self.assertIn(marker, notes)
        errors = {(e["status"], e["error"]) for e in route["errors"]}
        self.assertEqual(errors, {
            (400, "invalid_shape"), (403, "denied"),
            (409, "stale_target"), (409, "rule_conflict"),
        })
        self.assertIn("`POST /api/sessions/world`", self.doc)
        for marker in ("X-PT-Operator", "DesktopOperator.Allows", "同源", "invalid_shape",
                       "denied", "stale_target", "rule_conflict", "letter.delivered",
                       "dueAt", "候选ID", "操作号", "安全整数"):
            self.assertIn(marker, self.doc)

    def _catchup_route(self):
        route = next(
            (r for r in self.spec["routes"]
             if r["method"] == "POST" and r["path"] == "/api/sessions/catchup"),
            None,
        )
        self.assertIsNotNone(route, "POST /api/sessions/catchup 未登记")
        return route

    def test_catchup_route_contract(self):
        route = self._catchup_route()
        self.assertEqual(route["group"], "会话")
        self.assertTrue(route["mutating"])
        self.assertEqual(route["success"]["status"], 200)
        self.assertIn("application/json", route["success"]["contentType"])
        fields = set(route["success"]["fields"])
        for field in ("ok", "scope", "model", "protocol", "window", "active",
                      "pending", "remainingCalls", "remainingInput", "expiresAt"):
            self.assertIn(field, fields)
        params = {(p["in"], p["name"]): p for p in route["params"]}
        header = params.get(("header", "X-PT-Operator"))
        self.assertIsNotNone(header, "缺少 X-PT-Operator 请求头参数")
        self.assertTrue(header["required"])
        self.assertIn("桌面", header["description"])
        self.assertIn("Web/LAN", header["description"])
        action = params.get(("body", "action"))
        self.assertIsNotNone(action)
        self.assertTrue(action["required"])
        for value in ("status", "grant", "revoke"):
            self.assertIn(value, action["description"])
        for name in ("sessionId", "scope", "calls", "batchInput", "batchOutput",
                     "totalInput", "wallSeconds", "minutes", "tier2"):
            self.assertIn(("body", name), params, f"缺少 body 参数 {name}")
        scope = params[("body", "scope")]["description"]
        for marker in ("status", "grant", "revoke", "重启", "配置"):
            self.assertIn(marker, scope)
        ranges = {
            "calls": "1..64",
            "batchInput": "256..100000",
            "batchOutput": "128..2048",
            "totalInput": "256..2000000",
            "wallSeconds": "5..600",
            "minutes": "1..1440",
        }
        for name, marker in ranges.items():
            self.assertIn(marker, params[("body", name)]["description"], name)
        self.assertIn("二级", params[("body", "tier2")]["description"])
        self.assertIn("整理", params[("body", "sessionId")]["description"])
        self.assertIn("scratch", params[("body", "sessionId")]["description"])
        errors = {(e["status"], e["error"]) for e in route["errors"]}
        self.assertEqual(errors, {(400, "invalid_shape"), (403, "denied"), (409, "unavailable")})
        self.assertIn("`POST /api/sessions/catchup`", self.doc)
        for marker in ("X-PT-Operator", "invalid_shape", "denied", "unavailable",
                       "catchupScope", "重启", "配置", "扣费", *ranges.values()):
            self.assertIn(marker, self.doc)

    def test_chat_stream_catchup_scope_contract(self):
        route = next(r for r in self.spec["routes"]
                     if r["method"] == "POST" and r["path"] == "/api/chat/stream")
        params = {(p["in"], p["name"]): p for p in route["params"]}
        scope = params.get(("body", "catchupScope"))
        self.assertIsNotNone(scope, "chat/stream 缺少可选 catchupScope 参数")
        self.assertFalse(scope["required"])
        self.assertEqual(scope["type"], "string")
        self.assertIn("缺省", scope["description"])
        header = params.get(("header", "X-PT-Operator"))
        self.assertIsNotNone(header, "chat/stream 缺少可选 X-PT-Operator 参数")
        self.assertFalse(header["required"])
        self.assertIn("桌面", header["description"])
        self.assertIn("catchupScope", header["description"])
        self.assertIn("catchupScope", self.doc)
        self.assertIn("旧 API 不变", self.doc)

    def test_chat_stream_reuse_turn_contract(self):
        route = next(r for r in self.spec["routes"]
                     if r["method"] == "POST" and r["path"] == "/api/chat/stream")
        params = {(p["in"], p["name"]): p for p in route["params"]}
        reuse_id = params.get(("body", "reuseTurnId"))
        self.assertIsNotNone(reuse_id, "chat/stream 缺少可选 reuseTurnId 参数")
        self.assertFalse(reuse_id["required"])
        self.assertEqual(reuse_id["type"], "integer")
        reuse_ver = params.get(("body", "reuseTurnVersion"))
        self.assertIsNotNone(reuse_ver, "chat/stream 缺少可选 reuseTurnVersion 参数")
        self.assertFalse(reuse_ver["required"])
        self.assertEqual(reuse_ver["type"], "string")
        errors = {(e["status"], e["error"]) for e in route["errors"]}
        self.assertIn((400, "reuseTurnVersion is required when reuseTurnId is set"), errors)
        self.assertIn((409, "retry_turn_stale"), errors)
        self.assertIn("reuseTurnId", self.doc)
        self.assertIn("reuseTurnVersion", self.doc)
        self.assertIn("reuseTurnVersion is required when reuseTurnId is set", self.doc)
        self.assertIn("retry_turn_stale", self.doc)

    def test_chat_stream_protocol_param_compat_contract(self):
        route = next(r for r in self.spec["routes"]
                     if r["method"] == "POST" and r["path"] == "/api/chat/stream")
        self.assertIn("tool_trace", route["sse"]["events"])
        self.assertIn("protocol_param_compat", route.get("notes", ""))
        self.assertIn("protocol_param_compat", self.doc)
        self.assertIn("不跨轮残留", route.get("notes", ""))
        self.assertIn("不跨轮残留", self.doc)

    def test_cards_detail_script_source_version_is_not_authorization(self):
        route = next(r for r in self.spec["routes"]
                     if r["method"] == "GET" and r["path"] == "/api/cards/detail")
        params = {(p["in"], p["name"]): p for p in route["params"]}
        self.assertNotIn(("query", "scriptSourceVersion"), params)
        self.assertIn("scriptSourceVersion", route["success"]["fields"])
        self.assertIn("仅作版本标识，不是授权凭证", self.doc)
        self.assertIn("scriptSourceVersion", self.doc)

    def _find_route(self, method: str, path: str):
        route = next(
            (r for r in self.spec["routes"] if r["method"] == method and r["path"] == path),
            None,
        )
        self.assertIsNotNone(route, f"{method} {path} 未登记")
        return route

    def test_card_sidecar_and_workspace_routes_contract(self):
        # GET /api/cards/sidecar
        r = self._find_route("GET", "/api/cards/sidecar")
        self.assertEqual(r["group"], "健康与卡片")
        self.assertFalse(r["mutating"])
        self.assertEqual(set(r["success"]["fields"]), {"cardId", "manifest", "exists"})
        self.assertIn(("query", "id"), {(p["in"], p["name"]) for p in r["params"]})
        self.assertIn("`GET /api/cards/sidecar`", self.doc)
        for err in r["errors"]:
            self.assertNotIn("<err.Error()>", err["error"])

        # PUT /api/cards/sidecar
        r = self._find_route("PUT", "/api/cards/sidecar")
        self.assertEqual(r["group"], "健康与卡片")
        self.assertTrue(r["mutating"])
        self.assertEqual(set(r["success"]["fields"]), {"ok", "cardId", "manifest"})
        self.assertEqual({(p["in"], p["name"]) for p in r["params"]}, {("body", "cardId"), ("body", "manifest")})
        self.assertIn("`PUT /api/cards/sidecar`", self.doc)
        self.assertIn("world_spec_json", self.doc)
        for err in r["errors"]:
            self.assertNotIn("<err.Error()>", err["error"])

        # GET /api/cards/workspace
        r = self._find_route("GET", "/api/cards/workspace")
        self.assertEqual(r["group"], "健康与卡片")
        self.assertFalse(r["mutating"])
        self.assertEqual(set(r["success"]["fields"]), {"cardId", "mode", "available", "readOnly", "files"})
        self.assertIn(("query", "id"), {(p["in"], p["name"]) for p in r["params"]})
        self.assertIn("`GET /api/cards/workspace`", self.doc)
        for err in r["errors"]:
            self.assertNotIn("<err.Error()>", err["error"])

        # PUT /api/cards/workspace/mode
        r = self._find_route("PUT", "/api/cards/workspace/mode")
        self.assertEqual(r["group"], "健康与卡片")
        self.assertTrue(r["mutating"])
        self.assertEqual(set(r["success"]["fields"]), {"ok", "cardId", "mode", "available", "readOnly"})
        self.assertEqual({(p["in"], p["name"]) for p in r["params"]}, {("body", "cardId"), ("body", "mode")})
        self.assertIn("`PUT /api/cards/workspace/mode`", self.doc)
        for err in r["errors"]:
            self.assertNotIn("<err.Error()>", err["error"])

        # POST /api/cards/workspace/export
        r = self._find_route("POST", "/api/cards/workspace/export")
        self.assertEqual(r["group"], "健康与卡片")
        self.assertTrue(r["mutating"])
        self.assertEqual(set(r["success"]["fields"]), {"ok", "cardId", "readOnly", "export"})
        self.assertEqual({(p["in"], p["name"]) for p in r["params"]}, {("body", "cardId"), ("body", "includeMemories")})
        errors = {(e["status"], e["error"]) for e in r["errors"]}
        self.assertIn((409, "workspace_export_conflict"), errors)
        for err in r["errors"]:
            self.assertNotIn("<err.Error()>", err["error"])
        self.assertIn("`POST /api/cards/workspace/export`", self.doc)
        self.assertIn("workspace_export_conflict", self.doc)
        self.assertIn("export.workspaceDir", self.doc)

    def test_missing_route_is_rejected(self):
        broken = copy.deepcopy(self.spec)
        broken["routes"] = [r for r in broken["routes"] if r["path"] != "/api/health"]
        issues = checker.validate_spec(broken, self.go_routes, self.doc)
        self.assertTrue(any("漏项" in i and "/api/health" in i for i in issues), issues)

    def test_extra_and_duplicate_routes_are_rejected(self):
        broken = copy.deepcopy(self.spec)
        broken["routes"].append(copy.deepcopy(broken["routes"][0]))
        broken["routes"].append({"method": "GET", "path": "/api/not-real"})
        issues = checker.validate_spec(broken, self.go_routes, self.doc)
        self.assertTrue(any("重复定义" in i for i in issues), issues)
        self.assertTrue(any("多余项" in i and "/api/not-real" in i for i in issues), issues)

    def test_illegal_method_path_and_schema_are_rejected(self):
        broken = copy.deepcopy(self.spec)
        broken["routes"][0]["method"] = "FETCH"
        broken["routes"][0]["path"] = "/api/health?bad=1"
        broken["routes"][0]["success"]["contentType"] = "application/json"
        broken["routes"][0]["success"].pop("fields", None)
        broken["routes"][1]["params"] = [{"name": "", "in": "headers", "type": "", "required": "yes"}]
        broken["routes"][1]["errors"] = [{"status": 200, "error": "", "when": ""}]
        issues = checker.validate_spec(broken, self.go_routes, None, require_doc=False)
        joined = "\n".join(issues)
        self.assertIn("非法 HTTP 方法", joined)
        self.assertIn("非法路径", joined)
        self.assertIn("缺少字段 description", joined)
        self.assertIn("必须声明非空 success.fields", joined)
        self.assertIn("不在", joined)
        self.assertIn("400..599", joined)

    def test_sse_terminal_requirements_are_rejected(self):
        broken = copy.deepcopy(self.spec)
        route = next(r for r in broken["routes"] if r["path"] == "/api/chat/stream")
        route["sse"]["onErrorNoDone"] = False
        route["sse"]["terminal"] = ["done"]
        issues = checker.validate_spec(broken, self.go_routes, None, require_doc=False)
        self.assertTrue(any("onErrorNoDone" in i for i in issues), issues)
        self.assertTrue(any("缺少 error" in i or "缺少 [DONE]" in i for i in issues), issues)

    def test_markdown_omission_is_rejected(self):
        doc = self.doc.replace("`GET /api/health`", "`GET /api/removed`")
        issues = checker.validate_spec(self.spec, self.go_routes, doc)
        self.assertTrue(any("文档漏项" in i and "/api/health" in i for i in issues), issues)

    def test_parse_go_routes_rejects_bad_patterns(self):
        src = 'mux.HandleFunc("GET /api/a", h)\nmux.HandleFunc("BAD /api/b", h)\nmux.Handle("/", h)\nmux.Handle("/x", h)\n'
        routes, static, issues = checker.parse_go_routes(src)
        self.assertEqual(routes, [("GET", "/api/a")])
        self.assertIn("/x", static)
        self.assertTrue(any("非法的路由注册模式" in i for i in issues), issues)
        self.assertTrue(any("静态兜底路由" in i for i in issues), issues)

    def test_cli_exits_nonzero_for_missing_route(self):
        broken = copy.deepcopy(self.spec)
        broken["routes"] = [r for r in broken["routes"] if r["path"] != "/api/health"]
        with tempfile.NamedTemporaryFile("w", suffix=".json", encoding="utf-8", delete=False) as fh:
            json.dump(broken, fh, ensure_ascii=False)
            temp_spec = Path(fh.name)
        try:
            proc = subprocess.run(
                [sys.executable, str(SCRIPT), "--spec", str(temp_spec), "--skip-doc"],
                cwd=str(ROOT), capture_output=True, text=True,
            )
        finally:
            temp_spec.unlink(missing_ok=True)
        self.assertNotEqual(proc.returncode, 0, proc.stdout + proc.stderr)
        self.assertIn("漏项", proc.stderr)
        self.assertIn("/api/health", proc.stderr)

    def test_routes_and_credentials_contract(self):
        expected_routes = [
            ("GET", "/api/routes"),
            ("POST", "/api/routes"),
            ("PUT", "/api/routes"),
            ("DELETE", "/api/routes"),
            ("POST", "/api/routes/select"),
            ("POST", "/api/routes/credentials"),
            ("POST", "/api/routes/probe"),
        ]
        for method, path in expected_routes:
            route = self._find_route(method, path)
            self.assertEqual(route["group"], "Pi 与设置")
            self.assertIn(f"`{method} {path}`", self.doc)

        # Read routes must never expose plaintext apiKey or secret fields
        get_routes = self._find_route("GET", "/api/routes")
        self.assertFalse(get_routes["mutating"])
        self.assertEqual(
            set(get_routes["success"]["fields"]),
            {"configVersion", "schemaVersion", "activeSelection", "routes", "piModelsConfig", "piModelsNotice"},
        )
        read_fields = {f.lower() for f in get_routes["success"]["fields"]}
        self.assertNotIn("apikey", read_fields)
        self.assertNotIn("secret", read_fields)
        self.assertNotIn("secretvalue", read_fields)

        # POST /api/routes
        post_routes = self._find_route("POST", "/api/routes")
        self.assertTrue(post_routes["mutating"])
        self.assertEqual(
            {p["name"] for p in post_routes["params"] if p["in"] == "body"},
            {
                "configVersion", "displayName", "kind", "nativeProvider", "providerBrand",
                "api", "baseUrl", "authMode", "defaultModel", "models", "compat", "apiKey",
            },
        )
        self.assertEqual(
            set(post_routes["success"]["fields"]),
            {"configVersion", "route", "piModelsConfig", "piModelsUpdated", "piModelsNotice"},
        )

        # PUT /api/routes
        put_routes = self._find_route("PUT", "/api/routes")
        self.assertTrue(put_routes["mutating"])
        self.assertEqual(
            {p["name"] for p in put_routes["params"] if p["in"] == "body"},
            {
                "routeId", "version", "displayName", "providerBrand",
                "api", "baseUrl", "authMode", "defaultModel", "models", "compat",
            },
        )
        self.assertEqual(
            set(put_routes["success"]["fields"]),
            {
                "configVersion", "route", "credentialDetached", "budgetCleared",
                "piModelsConfig", "piModelsUpdated", "piModelsNotice",
            },
        )

        # DELETE /api/routes
        del_routes = self._find_route("DELETE", "/api/routes")
        self.assertTrue(del_routes["mutating"])
        self.assertEqual(
            {p["name"] for p in del_routes["params"] if p["in"] in ("query", "body")},
            {"routeId", "version"},
        )
        self.assertEqual(
            set(del_routes["success"]["fields"]),
            {"ok", "configVersion", "activeSelection", "piModelsConfig", "piModelsUpdated", "piModelsNotice"},
        )

        # POST /api/routes/select
        select_route = self._find_route("POST", "/api/routes/select")
        self.assertTrue(select_route["mutating"])
        self.assertEqual(
            {p["name"] for p in select_route["params"] if p["in"] == "body"},
            {"configVersion", "routeId", "modelId", "summaryMode", "summaryRouteId", "summaryModelId"},
        )
        self.assertEqual(
            set(select_route["success"]["fields"]),
            {"configVersion", "activeSelection", "budgetCleared", "catchupRevoked"},
        )

        # Credential write route contract
        creds = self._find_route("POST", "/api/routes/credentials")
        self.assertTrue(creds["mutating"])
        self.assertEqual(
            {p["name"] for p in creds["params"] if p["in"] == "body"},
            {"routeId", "version", "action", "apiKey"},
        )
        self.assertEqual(
            set(creds["success"]["fields"]),
            {
                "ok", "configVersion", "routeId", "authMode", "credentialRef",
                "credentialStatus", "credentialVersion", "piModelsConfig",
                "piModelsUpdated", "piModelsNotice",
            },
        )
        cred_errors = {(e["status"], e["error"]) for e in creds["errors"]}
        for required_err in (
            (403, "denied"),
            (400, "invalid_credential_syntax"),
            (409, "revision_conflict"),
        ):
            self.assertIn(required_err, cred_errors)

        # Probe route contract
        probe = self._find_route("POST", "/api/routes/probe")
        self.assertFalse(probe["mutating"])
        self.assertEqual(
            set(probe["success"]["fields"]),
            {"models", "api", "routeId"},
        )
        probe_errors = {(e["status"], e["error"]) for e in probe["errors"]}
        for required_err in (
            (403, "denied"),
            (400, "credential_scope_mismatch"),
            (400, "credential_required"),
            (400, "unsupported_protocol"),
        ):
            self.assertIn(required_err, probe_errors)

        # Key security markers in HTTP_API.md
        for marker in (
            "X-PT-Operator",
            "invalid_credential_syntax",
            "credential_scope_mismatch",
            "summary_status=unresolved",
            "unsupported_protocol",
            "Origin: null",
        ):
            self.assertIn(marker, self.doc)

    def test_p2_catalog_and_selection_contract(self):
        """P2 catalog 4-state metadata, strict selection errors, and stale_selection stream contract."""
        pi_models = self._find_route("GET", "/api/pi/models")
        self.assertFalse(pi_models["mutating"])
        for field in (
            "piModels",
            "models",
            "activeModel",
            "pi",
            "piModelsConfig",
            "configVersion",
            "activeSelection",
            "effectiveRuntimeMode",
        ):
            self.assertIn(field, pi_models["success"]["fields"])
        for marker in (
            "catalogVisible",
            "credentialReady",
            "selectable",
            "unselectableReason",
            "active",
        ):
            self.assertIn(marker, pi_models["notes"])

        select_route = self._find_route("POST", "/api/routes/select")
        select_errors = {(e["status"], e["error"]) for e in select_route["errors"]}
        self.assertIn((400, "model_not_found"), select_errors)

        chat_stream = self._find_route("POST", "/api/chat/stream")
        body_params = {p["name"] for p in chat_stream["params"] if p["in"] == "body"}
        self.assertIn("routeId", body_params)
        self.assertIn("configVersion", body_params)
        stream_errors = {(e["status"], e["error"]) for e in chat_stream["errors"]}
        self.assertIn((400, "invalid configVersion"), stream_errors)
        self.assertIn((409, "stale_selection"), stream_errors)
        self.assertIn("turnRoute", chat_stream["notes"])
        self.assertIn("configuredApi", chat_stream["notes"])
        self.assertIn("fallbackUsed", chat_stream["notes"])
        self.assertIn("context_length_exceeded", chat_stream["notes"])

        for marker in (
            "catalogVisible",
            "credentialReady",
            "selectable",
            "unselectableReason",
            "model_not_found",
            "stale_selection",
            "turnRoute",
            "configuredApi",
            "fallbackUsed",
            "context_length_exceeded",
        ):
            self.assertIn(marker, self.doc)


if __name__ == "__main__":
    unittest.main()
