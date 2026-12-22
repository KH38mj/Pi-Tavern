#!/usr/bin/env python3
"""Validate docs/devtools/http-api.json and HTTP_API.md against internal/webui/server.go.

Exit code 0 only when every business route registered in server.go is documented
exactly once with a legal method/path and a complete schema, and the Markdown
reference mentions every route.
"""
from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DEFAULT_SOURCE = ROOT / "internal/webui/server.go"
DEFAULT_SPEC = ROOT / "docs/devtools/http-api.json"
DEFAULT_DOC = ROOT / "docs/devtools/HTTP_API.md"

ALLOWED_METHODS = {"GET", "POST", "PUT", "DELETE", "PATCH", "HEAD", "OPTIONS"}
PARAM_LOCATIONS = {"query", "body", "multipart", "path", "header"}
ROUTE_FIELDS = {
    "method", "path", "group", "summary", "mutating", "params",
    "success", "errors", "sideEffects",
}
ROUTE_KEY_RE = re.compile(r"^(GET|POST|PUT|DELETE|PATCH|HEAD|OPTIONS) (/[^\s?#]*)$")
REGISTER_RE = re.compile(r'mux\.Handle(?:Func)?\(\s*"([^"]+)"')


def parse_go_routes(source_text: str):
    """Return (business_routes, static_patterns, issues) from server.go source."""
    routes = []
    static = []
    issues = []
    for lineno, line in enumerate(source_text.splitlines(), 1):
        stripped = line.strip()
        if stripped.startswith("//"):
            continue
        match = REGISTER_RE.search(line)
        if not match:
            continue
        pattern = match.group(1)
        if pattern.startswith("/"):
            static.append(pattern)
            continue
        key_match = ROUTE_KEY_RE.match(pattern)
        if not key_match:
            issues.append(f"server.go:{lineno}: 非法的路由注册模式 {pattern!r}（应为 \"METHOD /path\"）")
            continue
        method, path = key_match.groups()
        routes.append((method, path))
    if not routes:
        issues.append("server.go: 未解析到任何业务路由")
    if static != ["/"]:
        issues.append(f"server.go: 预期仅有一个静态兜底路由 \"/\"，实际为 {static!r}")
    seen = set()
    for key in routes:
        if key in seen:
            issues.append(f"server.go: 重复注册路由 {key[0]} {key[1]}")
        seen.add(key)
    return routes, static, issues


def _check_params(route_label, params, issues):
    if not isinstance(params, list):
        issues.append(f"{route_label}: params 必须为数组")
        return
    seen = set()
    for idx, param in enumerate(params):
        where = f"{route_label}: params[{idx}]"
        if not isinstance(param, dict):
            issues.append(f"{where} 必须为对象")
            continue
        for field in ("name", "in", "type", "required", "description"):
            if field not in param:
                issues.append(f"{where} 缺少字段 {field}")
        name = param.get("name")
        loc = param.get("in")
        if not isinstance(name, str) or not name.strip():
            issues.append(f"{where}.name 必须为非空字符串")
        if loc not in PARAM_LOCATIONS:
            issues.append(f"{where}.in={loc!r} 不在 {sorted(PARAM_LOCATIONS)} 中")
        if not isinstance(param.get("type"), str) or not param.get("type", "").strip():
            issues.append(f"{where}.type 必须为非空字符串")
        if not isinstance(param.get("required"), bool):
            issues.append(f"{where}.required 必须为布尔值")
        if not isinstance(param.get("description"), str) or not param.get("description", "").strip():
            issues.append(f"{where}.description 必须为非空字符串")
        key = (loc, name)
        if key in seen:
            issues.append(f"{where}: 重复参数 {loc} {name}")
        seen.add(key)


def _check_errors(route_label, errors, issues):
    if not isinstance(errors, list):
        issues.append(f"{route_label}: errors 必须为数组")
        return
    for idx, err in enumerate(errors):
        where = f"{route_label}: errors[{idx}]"
        if not isinstance(err, dict):
            issues.append(f"{where} 必须为对象")
            continue
        status = err.get("status")
        if not isinstance(status, int) or isinstance(status, bool) or not (400 <= status <= 599):
            issues.append(f"{where}.status 必须为 400..599 的整数")
        for field in ("error", "when"):
            if not isinstance(err.get(field), str) or not err.get(field, "").strip():
                issues.append(f"{where}.{field} 必须为非空字符串")


def _check_sse(route_label, route, issues):
    sse = route.get("sse")
    if route["path"] != "/api/chat/stream":
        if sse is not None:
            issues.append(f"{route_label}: 仅 /api/chat/stream 可声明 sse")
        return
    if not isinstance(sse, dict):
        issues.append(f"{route_label}: 缺少 sse 终态说明对象")
        return
    if not str(route.get("success", {}).get("contentType", "")).startswith("text/event-stream"):
        issues.append(f"{route_label}: success.contentType 必须为 text/event-stream")
    for field in ("contentType", "frameFormat", "successTerminal", "failureTerminal", "commitRules"):
        if not isinstance(sse.get(field), str) or not sse.get(field, "").strip():
            issues.append(f"{route_label}: sse.{field} 必须为非空字符串")
    events = sse.get("events")
    if not isinstance(events, list) or not events or not all(isinstance(x, str) and x for x in events):
        issues.append(f"{route_label}: sse.events 必须为非空字符串数组")
    else:
        for event in ("delta", "done", "error", "user_turn", "vars_updated", "usage"):
            if event not in events:
                issues.append(f"{route_label}: sse.events 缺少 {event}")
    terminal = sse.get("terminal")
    if not isinstance(terminal, list) or not all(isinstance(x, str) for x in terminal):
        issues.append(f"{route_label}: sse.terminal 必须为字符串数组")
    else:
        for marker in ("done", "error", "[DONE]"):
            if marker not in terminal:
                issues.append(f"{route_label}: sse.terminal 缺少 {marker}")
    if sse.get("onErrorNoDone") is not True:
        issues.append(f"{route_label}: sse.onErrorNoDone 必须为 true（失败终态不得出现 done）")


def validate_spec(spec, go_routes, doc_text=None, require_doc=True):
    """Return a list of human-readable validation issues (empty means valid)."""
    issues = []
    if not isinstance(spec, dict):
        return ["spec: 顶层必须为 JSON 对象"]
    for field in ("schemaVersion", "source", "title", "global", "routes"):
        if field not in spec:
            issues.append(f"spec: 缺少顶层字段 {field}")
    if spec.get("schemaVersion") != 1:
        issues.append("spec.schemaVersion 必须为 1")
    if spec.get("source") != "internal/webui/server.go":
        issues.append("spec.source 必须为 internal/webui/server.go")
    if not isinstance(spec.get("global"), dict):
        issues.append("spec.global 必须为对象")
    routes = spec.get("routes")
    if not isinstance(routes, list) or not routes:
        issues.append("spec.routes 必须为非空数组")
        return issues

    go_keys = list(go_routes)
    go_set = set(go_keys)
    spec_keys = []
    for idx, route in enumerate(routes):
        label = f"spec.routes[{idx}]"
        if not isinstance(route, dict):
            issues.append(f"{label} 必须为对象")
            continue
        method = route.get("method")
        path = route.get("path")
        if isinstance(method, str) and isinstance(path, str):
            label = f"{method} {path}"
        else:
            issues.append(f"{label}: method/path 必须为字符串")
            continue
        for field in sorted(ROUTE_FIELDS):
            if field not in route:
                issues.append(f"{label}: 缺少字段 {field}")
        if method not in ALLOWED_METHODS:
            issues.append(f"{label}: 非法 HTTP 方法 {method!r}")
        if not path.startswith("/") or re.search(r"[\s?#]", path):
            issues.append(f"{label}: 非法路径 {path!r}（须以 / 开头且不含空白、?、#）")
        if not isinstance(route.get("summary"), str) or not route.get("summary", "").strip():
            issues.append(f"{label}: summary 必须为非空字符串")
        if not isinstance(route.get("group"), str) or not route.get("group", "").strip():
            issues.append(f"{label}: group 必须为非空字符串")
        if not isinstance(route.get("mutating"), bool):
            issues.append(f"{label}: mutating 必须为布尔值")
        _check_params(label, route.get("params"), issues)
        _check_errors(label, route.get("errors"), issues)
        side_effects = route.get("sideEffects")
        if not isinstance(side_effects, list) or not all(isinstance(x, str) and x.strip() for x in side_effects):
            issues.append(f"{label}: sideEffects 必须为字符串数组")
        success = route.get("success")
        if not isinstance(success, dict):
            issues.append(f"{label}: success 必须为对象")
        else:
            status = success.get("status")
            if not isinstance(status, int) or isinstance(status, bool) or not (100 <= status <= 599):
                issues.append(f"{label}: success.status 必须为 100..599 的整数")
            ct = success.get("contentType")
            if not isinstance(ct, str) or not ct.strip():
                issues.append(f"{label}: success.contentType 必须为非空字符串")
            elif "application/json" in ct:
                fields = success.get("fields")
                if not isinstance(fields, list) or not fields or not all(isinstance(x, str) and x.strip() for x in fields):
                    issues.append(f"{label}: JSON 成功响应必须声明非空 success.fields")
        _check_sse(label, route, issues)
        key = (method, path)
        if key in spec_keys:
            issues.append(f"{label}: 在 spec 中重复定义")
        spec_keys.append(key)

    spec_set = set(spec_keys)
    for method, path in go_keys:
        if (method, path) not in spec_set:
            issues.append(f"漏项: server.go 注册的 {method} {path} 未出现在 http-api.json")
    for key in spec_keys:
        if key not in go_set:
            issues.append(f"多余项: http-api.json 中的 {key[0]} {key[1]} 在 server.go 中不存在")

    if require_doc and doc_text is not None:
        for method, path in spec_keys:
            if f"`{method} {path}`" not in doc_text:
                issues.append(f"文档漏项: HTTP_API.md 未包含 `{method} {path}`")
        for marker in ("data: [DONE]", "type=done", "type=error", "/api/health", "/api/sessions",
                       "/api/chat/stream", "/api/sessions/detail", "/api/sessions/vars/events", "/api/turn/audit"):
            if marker not in doc_text:
                issues.append(f"文档缺少关键说明/示例标记 {marker!r}")
    return issues


def main(argv=None):
    parser = argparse.ArgumentParser(description="Check HTTP API spec and docs against Go routes")
    parser.add_argument("--source", type=Path, default=DEFAULT_SOURCE, help="Go server.go path")
    parser.add_argument("--spec", type=Path, default=DEFAULT_SPEC, help="http-api.json path")
    parser.add_argument("--doc", type=Path, default=DEFAULT_DOC, help="HTTP_API.md path")
    parser.add_argument("--skip-doc", action="store_true", help="only validate the JSON spec")
    args = parser.parse_args(argv)

    issues = []
    if not args.source.is_file():
        issues.append(f"找不到源文件: {args.source}")
        go_routes = []
    else:
        go_routes, _static, parse_issues = parse_go_routes(args.source.read_text(encoding="utf-8"))
        issues.extend(parse_issues)
    if not args.spec.is_file():
        issues.append(f"找不到清单文件: {args.spec}")
        spec = None
    else:
        try:
            spec = json.loads(args.spec.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            issues.append(f"JSON 解析失败: {exc}")
            spec = None
    doc_text = None
    if not args.skip_doc:
        if not args.doc.is_file():
            issues.append(f"找不到文档文件: {args.doc}")
        else:
            doc_text = args.doc.read_text(encoding="utf-8")
    if spec is not None:
        issues.extend(validate_spec(spec, go_routes, doc_text, require_doc=not args.skip_doc))

    if issues:
        for issue in issues:
            print(f"ERROR: {issue}", file=sys.stderr)
        print(f"FAILED: {len(issues)} issue(s)", file=sys.stderr)
        return 1
    print(f"OK: {len(spec['routes'])} routes documented and validated against {len(go_routes)} Go registrations")
    return 0


if __name__ == "__main__":
    sys.exit(main())
