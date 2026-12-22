#!/usr/bin/env python3
"""Offline regression tests for THEME-1 palette pack validator and docs.

Run from the repository root with:

  python scripts/test_palette.py

Uses only the Python standard library and temporary directories. No network,
no personal configuration, no real cards and no installed executable.
"""
from __future__ import annotations

import ast
import copy
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.dont_write_bytecode = True
ROOT = Path(__file__).resolve().parents[1]
SCRIPT = ROOT / "scripts" / "check_palette.py"
TEMPLATE = ROOT / "examples" / "palettes" / "harbor.ptui"
DOC = ROOT / "docs" / "PALETTES.md"
sys.path.insert(0, str(ROOT / "scripts"))

import check_palette as cp  # noqa: E402


VALID = {
    "apiVersion": 1,
    "id": "harbor",
    "name": "港湾",
    "version": "1.0.0",
    "resources": {"dark": "#848484", "light": "#225785"},
}


def make_pack(**changes):
    pack = copy.deepcopy(VALID)
    for key, value in changes.items():
        if value is _MISSING:
            pack.pop(key, None)
        elif key == "resources":
            pack["resources"] = value
        else:
            pack[key] = value
    return pack


class _Missing:
    pass


_MISSING = _Missing()


def to_bytes(pack):
    return json.dumps(pack, ensure_ascii=False).encode("utf-8")


def check(pack):
    return cp.validate_palette_bytes(to_bytes(pack))


def error_codes(errors):
    return {item["code"] for item in errors}


class ValidatorPositiveTests(unittest.TestCase):
    def test_valid_pack_returns_canonical_object(self):
        pack, errors = check(VALID)
        self.assertEqual(errors, [])
        self.assertEqual(pack, VALID)

    def test_accepts_json_whitespace_around_document(self):
        raw = b"\n\t " + to_bytes(VALID) + b"\r\n"
        pack, errors = cp.validate_palette_bytes(raw)
        self.assertEqual(errors, [])
        self.assertEqual(pack, VALID)

    def test_accepts_exact_maximum_file_size(self):
        raw = to_bytes(VALID)
        padded = raw + b" " * (cp.MAX_FILE_BYTES - len(raw))
        self.assertEqual(len(padded), cp.MAX_FILE_BYTES)
        pack, errors = cp.validate_palette_bytes(padded)
        self.assertEqual(errors, [])
        self.assertEqual(pack, VALID)

    def test_accepts_boundary_values(self):
        cases = [
            make_pack(id="a"),
            make_pack(id="a" + "b" * 31),
            make_pack(id="a-1-z"),
            make_pack(id="darkness"),
            make_pack(name="\u4e00"),
            make_pack(name="\u9fff"),
            make_pack(name="a"),
            make_pack(name="A" * 32),
            make_pack(name="港湾 1-A"),
            make_pack(version="123.456.789"),
            make_pack(version="01.02.003"),
            make_pack(version="0.0.0"),
            make_pack(resources={"dark": "#848484", "light": "#225785"}),
            make_pack(resources={"dark": "#abcdef", "light": "#1a4d80"}),
            make_pack(resources={"dark": "#ABCDEF", "light": "#1A4D80"}),
        ]
        for pack in cases:
            with self.subTest(pack=pack):
                got, errors = check(pack)
                self.assertEqual(errors, [])
                self.assertEqual(got, pack)

    def test_contrast_boundary_just_above_and_below(self):
        low, errors = check(make_pack(resources={"dark": "#838383", "light": "#225785"}))
        self.assertIsNone(low)
        self.assertIn("contrast_too_low", error_codes(errors))
        high, errors = check(make_pack(resources={"dark": "#848484", "light": "#225785"}))
        self.assertEqual(errors, [])
        self.assertIsNotNone(high)


class FileFormatTests(unittest.TestCase):
    def test_rejects_bom(self):
        raw = b"\xef\xbb\xbf" + to_bytes(VALID)
        pack, errors = cp.validate_palette_bytes(raw)
        self.assertIsNone(pack)
        self.assertEqual(error_codes(errors), {"utf8_bom"})

    def test_rejects_oversize(self):
        raw = to_bytes(VALID)
        raw += b" " * (cp.MAX_FILE_BYTES + 1 - len(raw))
        self.assertEqual(len(raw), cp.MAX_FILE_BYTES + 1)
        pack, errors = cp.validate_palette_bytes(raw)
        self.assertIsNone(pack)
        self.assertEqual(error_codes(errors), {"file_too_large"})

    def test_rejects_invalid_utf8(self):
        for raw in (b"\xff\xfe{}", b'{"name":"\xc3"}', b"{\xc3\x28}"):
            with self.subTest(raw=raw):
                pack, errors = cp.validate_palette_bytes(raw)
                self.assertIsNone(pack)
                self.assertEqual(error_codes(errors), {"invalid_utf8"})

    def test_rejects_malformed_json(self):
        bad_documents = [
            b"",
            b"{",
            b"[]",
            b'"text"',
            b"null",
            to_bytes(VALID) + b" trailing",
            b'{"apiVersion":1,"id":"harbor","name":"\xe6\xb8\xaf\xe6\xb9\xbe","version":"1.0.0","resources":{"dark":"#848484","light":"#225785",}}',
            b'// comment\n' + to_bytes(VALID),
            b"{'apiVersion':1}",
            b'{"apiVersion":1,"id":"harbor","name":"\xe6\xb8\xaf\t\xe6\xb9\xbe","version":"1.0.0","resources":{"dark":"#848484","light":"#225785"}}',
            b"[" * 1500 + b"]" * 1500,
        ]
        for raw in bad_documents:
            with self.subTest(raw=raw[:60]):
                pack, errors = cp.validate_palette_bytes(raw)
                self.assertIsNone(pack)
                self.assertIn(error_codes(errors), ({"json_invalid"}, {"top_level_not_object"}))

    def test_rejects_duplicate_keys_at_every_level(self):
        top = (
            b'{"apiVersion":1,"id":"harbor","id":"harbor","name":"\xe6\xb8\xaf\xe6\xb9\xbe",'
            b'"version":"1.0.0","resources":{"dark":"#848484","light":"#225785"}}'
        )
        nested = (
            b'{"apiVersion":1,"id":"harbor","name":"\xe6\xb8\xaf\xe6\xb9\xbe",'
            b'"version":"1.0.0","resources":{"dark":"#848484","dark":"#848484","light":"#225785"}}'
        )
        escaped = (
            b'{"apiVersion":1,"id":"harbor","\\u0069d":"harbor","name":"\xe6\xb8\xaf\xe6\xb9\xbe",'
            b'"version":"1.0.0","resources":{"dark":"#848484","light":"#225785"}}'
        )
        for raw in (top, nested, escaped):
            with self.subTest(raw=raw):
                pack, errors = cp.validate_palette_bytes(raw)
                self.assertIsNone(pack)
                self.assertEqual(error_codes(errors), {"json_duplicate_key"})

    def test_rejects_non_finite_numbers(self):
        for token in (b"NaN", b"Infinity", b"-Infinity"):
            raw = (
                b'{"apiVersion":' + token + b',"id":"harbor","name":"\xe6\xb8\xaf\xe6\xb9\xbe",'
                b'"version":"1.0.0","resources":{"dark":"#848484","light":"#225785"}}'
            )
            with self.subTest(token=token):
                pack, errors = cp.validate_palette_bytes(raw)
                self.assertIsNone(pack)
                self.assertEqual(error_codes(errors), {"json_non_finite_number"})


class StrictSchemaTests(unittest.TestCase):
    def test_missing_fields(self):
        for field in ("apiVersion", "id", "name", "version", "resources"):
            with self.subTest(field=field):
                pack, errors = check(make_pack(**{field: _MISSING}))
                self.assertIsNone(pack)
                self.assertIn({"code": "missing_field", "field": field}, errors)
                self.assertEqual(error_codes(errors), {"missing_field"})
        for color in ("dark", "light"):
            resources = {"dark": "#848484", "light": "#225785"}
            resources.pop(color)
            pack, errors = check(make_pack(resources=resources))
            self.assertIsNone(pack)
            self.assertEqual(errors, [{"code": "missing_field", "field": "resources." + color}])

    def test_unknown_and_extra_fields(self):
        for key in ("css", "html", "script", "url", "path", "background", "palette", "extra"):
            with self.subTest(key=key):
                pack, errors = check({**copy.deepcopy(VALID), key: "x"})
                self.assertIsNone(pack)
                self.assertEqual(error_codes(errors), {"unknown_field"})
        for key in ("accent", "darkBg", "script", "url", "style"):
            with self.subTest(key=key):
                resources = {"dark": "#848484", "light": "#225785", key: "#ffffff"}
                pack, errors = check(make_pack(resources=resources))
                self.assertIsNone(pack)
                self.assertEqual(errors, [{"code": "unknown_field", "field": "resources"}])

    def test_case_variants_are_rejected(self):
        for key in ("ID", "ApiVersion", "Name", "Version", "Resources"):
            with self.subTest(key=key):
                bad = copy.deepcopy(VALID)
                bad[key] = bad.pop(key.lower() if key != "ApiVersion" else "apiVersion")
                pack, errors = check(bad)
                self.assertIsNone(pack)
                self.assertIn("field_case_variant", error_codes(errors))
        for key in ("Dark", "LIGHT"):
            with self.subTest(key=key):
                resources = {"dark": "#848484", "light": "#225785"}
                real = "dark" if key == "Dark" else "light"
                resources[key] = resources.pop(real)
                pack, errors = check(make_pack(resources=resources))
                self.assertIsNone(pack)
                self.assertIn(
                    {"code": "field_case_variant", "field": "resources"}, errors
                )
                self.assertIn("missing_field", error_codes(errors))

    def test_null_values_are_rejected(self):
        for field in ("apiVersion", "id", "name", "version", "resources"):
            with self.subTest(field=field):
                pack, errors = check(make_pack(**{field: None}))
                self.assertIsNone(pack)
                self.assertEqual(errors, [{"code": "null_not_allowed", "field": field}])
        for color in ("dark", "light"):
            resources = {"dark": "#848484", "light": "#225785"}
            resources[color] = None
            pack, errors = check(make_pack(resources=resources))
            self.assertIsNone(pack)
            self.assertEqual(
                errors, [{"code": "null_not_allowed", "field": "resources." + color}]
            )

    def test_wrong_types_are_rejected(self):
        pack, errors = check(make_pack(apiVersion=[1]))
        self.assertIsNone(pack)
        self.assertEqual(error_codes(errors), {"invalid_api_version"})
        for field, value in (
            ("id", 7),
            ("id", True),
            ("name", ["港湾"]),
            ("version", 1),
            ("resources", []),
            ("resources", "dark"),
        ):
            with self.subTest(field=field, value=value):
                pack, errors = check(make_pack(**{field: value}))
                self.assertIsNone(pack)
                self.assertEqual(error_codes(errors), {"invalid_type"})

    def test_api_version_is_numeric_literal_one_only(self):
        for value in (0, 2, -1, True, False, "1", 1.0, 1.5):
            with self.subTest(value=value):
                pack, errors = check(make_pack(apiVersion=value))
                self.assertIsNone(pack)
                self.assertEqual(error_codes(errors), {"invalid_api_version"})
        for literal in (b"1.0", b"1e0", b"01", b"1.00"):
            raw = (
                b'{"apiVersion":' + literal + b',"id":"harbor","name":"\xe6\xb8\xaf\xe6\xb9\xbe",'
                b'"version":"1.0.0","resources":{"dark":"#848484","light":"#225785"}}'
            )
            with self.subTest(literal=literal):
                pack, errors = cp.validate_palette_bytes(raw)
                self.assertIsNone(pack)
                self.assertIn(error_codes(errors), ({"invalid_api_version"}, {"json_invalid"}))


class FieldRuleTests(unittest.TestCase):
    def test_id_rules(self):
        invalid = [
            "", "A", "Harbor", "1a", "-a", "_a", "a_b", "a b", "港湾",
            "a" * 33, "a.b", "a/b", "a\b", "a@b", "a\nb",
        ]
        for value in invalid:
            with self.subTest(value=value):
                pack, errors = check(make_pack(id=value))
                self.assertIsNone(pack)
                self.assertEqual(errors, [{"code": "invalid_id", "field": "id"}])
        for reserved in ("dark", "light", "cassette", "crimson", "sky", "default"):
            with self.subTest(reserved=reserved):
                pack, errors = check(make_pack(id=reserved))
                self.assertIsNone(pack)
                self.assertEqual(errors, [{"code": "reserved_id", "field": "id"}])

    def test_name_rules(self):
        invalid = [
            "", " ", " a", "a ", " 港湾", "港湾 ", "港湾\t", "港湾\n",
            "港湾!", "港湾/", "港湾<script>", "港湾🌊", "１", "a" * 33,
            "\u3400", "\ua000", "港湾\u3000", "港湾．", "港湾_",
        ]
        for value in invalid:
            with self.subTest(value=value):
                pack, errors = check(make_pack(name=value))
                self.assertIsNone(pack)
                self.assertEqual(errors, [{"code": "invalid_name", "field": "name"}])
        for value in ("港湾", "X", "x 9-z", "\u4e00\u9fff", "A" * 32, "a  b"):
            with self.subTest(value=value):
                pack, errors = check(make_pack(name=value))
                self.assertEqual(errors, [])
                self.assertEqual(pack["name"], value)

    def test_version_rules(self):
        invalid = [
            "", "1", "1.0", "1.2.3.4", "1234.1.1", "1.1234.1", "1.1.1234",
            ".1.1", "1..1", "1.1.", "v1.0.0", "1.0.0-rc", "1.0.a", "１.0.0",
            "1.0.0 ", " 1.0.0", "1.0.0\n",
        ]
        for value in invalid:
            with self.subTest(value=value):
                pack, errors = check(make_pack(version=value))
                self.assertIsNone(pack)
                self.assertEqual(errors, [{"code": "invalid_version", "field": "version"}])

    def test_color_rules(self):
        invalid = [
            "", "red", "#fff", "#12345", "#1234567", "#12345g", "81C4EA",
            " #81C4EA", "#81C4EA ", "url(#ffffff)", "rgb(1,2,3)",
            "#81C4EA;background:url(x)", "##81C4EA",
        ]
        for value in invalid:
            with self.subTest(value=value):
                resources = {"dark": "#848484", "light": "#225785"}
                resources["dark"] = value
                pack, errors = check(make_pack(resources=resources))
                self.assertIsNone(pack)
                self.assertIn({"code": "invalid_color", "field": "resources.dark"}, errors)
        resources = {"dark": "#848484", "light": 123}
        pack, errors = check(make_pack(resources=resources))
        self.assertIsNone(pack)
        self.assertEqual(errors, [{"code": "invalid_type", "field": "resources.light"}])

    def test_contrast_checks_both_slots_against_required_backgrounds(self):
        cases = [
            ({"dark": "#000000", "light": "#225785"}, "resources.dark"),
            ({"dark": "#1f1c19", "light": "#225785"}, "resources.dark"),
            ({"dark": "#848484", "light": "#ffffff"}, "resources.light"),
            ({"dark": "#848484", "light": "#faf7f0"}, "resources.light"),
        ]
        for resources, field in cases:
            with self.subTest(resources=resources):
                pack, errors = check(make_pack(resources=resources))
                self.assertIsNone(pack)
                self.assertIn({"code": "contrast_too_low", "field": field}, errors)
        both = {"dark": "#000000", "light": "#ffffff"}
        pack, errors = check(make_pack(resources=both))
        self.assertIsNone(pack)
        self.assertEqual(
            sorted((e["code"], e["field"]) for e in errors),
            [
                ("contrast_too_low", "resources.dark"),
                ("contrast_too_low", "resources.light"),
            ],
        )

    def test_rejects_embedded_markup_paths_urls_and_styles(self):
        attempts = [
            make_pack(name="<script>alert(1)</script>"),
            make_pack(name="港湾 https://example.invalid"),
            make_pack(name="港湾;color:red"),
            make_pack(id="../harbor"),
            make_pack(resources={"dark": "#848484", "light": "#225785;background:url(https://x)"}),
            {**copy.deepcopy(VALID), "url": "https://example.invalid/x.css"},
            {**copy.deepcopy(VALID), "css": "body{background:url(x)}"},
            {**copy.deepcopy(VALID), "html": "<style>body{}</style>"},
            {**copy.deepcopy(VALID), "script": "alert(1)"},
            {**copy.deepcopy(VALID), "path": "C:/Windows/System32"},
        ]
        for pack_in in attempts:
            with self.subTest(pack=pack_in):
                pack, errors = check(pack_in)
                self.assertIsNone(pack)
                self.assertTrue(errors)


class CliTests(unittest.TestCase):
    def run_cli(self, *args):
        env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")
        return subprocess.run(
            [sys.executable, "-B", str(SCRIPT), *map(str, args)],
            capture_output=True,
            text=True,
            encoding="utf-8",
            env=env,
        )

    def parse_output(self, proc):
        self.assertEqual(proc.stderr, "")
        text = proc.stdout
        self.assertTrue(text.endswith("\n"))
        self.assertEqual(text.count("\n"), 1)
        return json.loads(text)

    def test_template_passes_with_exit_zero_and_canonical_pack(self):
        proc = self.run_cli(TEMPLATE)
        self.assertEqual(proc.returncode, 0)
        out = self.parse_output(proc)
        self.assertEqual(out, {"ok": True, "pack": {
            "apiVersion": 1,
            "id": "harbor",
            "name": "港湾",
            "version": "1.0.0",
            "resources": {"dark": "#81C4EA", "light": "#225785"},
        }})

    def test_json_suffix_is_accepted(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "harbor.json"
            path.write_bytes(TEMPLATE.read_bytes())
            proc = self.run_cli(path)
            self.assertEqual(proc.returncode, 0)
            self.assertTrue(self.parse_output(proc)["ok"])

    def test_invalid_palettes_exit_one_without_echoing_untrusted_text(self):
        canary = "SECRET_CANARY_VALUE"
        raw_cases = [
            (
                "semantic.json",
                json.dumps({**VALID, "name": f"<script>{canary}</script>"}, ensure_ascii=False),
            ),
            (
                "unknown.json",
                json.dumps({**VALID, f"{canary}_FIELD": canary}, ensure_ascii=False),
            ),
            (
                "duplicate.json",
                '{"apiVersion":1,"id":"harbor","id":"' + canary + '","name":"港湾",'
                '"version":"1.0.0","resources":{"dark":"#848484","light":"#225785"}}',
            ),
            ("syntax.json", '{"apiVersion":1,"name":"' + canary + '"'),
            ("value.json", json.dumps({**VALID, "version": canary})),
        ]
        with tempfile.TemporaryDirectory() as tmp:
            for name, text in raw_cases:
                with self.subTest(name=name):
                    path = Path(tmp) / name
                    path.write_text(text, encoding="utf-8")
                    proc = self.run_cli(path)
                    self.assertEqual(proc.returncode, 1)
                    out = self.parse_output(proc)
                    self.assertFalse(out["ok"])
                    self.assertNotIn(canary, proc.stdout)
                    self.assertNotIn(canary.lower(), proc.stdout.lower())

    def test_error_paths_never_echo_paths_or_arguments(self):
        canary = "CANARY_PATH_TOKEN"
        with tempfile.TemporaryDirectory() as tmp:
            wrong_ext = Path(tmp) / f"{canary}.txt"
            wrong_ext.write_bytes(TEMPLATE.read_bytes())
    def test_error_paths_never_echo_paths_or_arguments(self):
        canary = "CANARY_PATH_TOKEN"
        with tempfile.TemporaryDirectory() as tmp:
            wrong_ext = Path(tmp) / f"{canary}.txt"
            wrong_ext.write_bytes(TEMPLATE.read_bytes())
            proc = self.run_cli(wrong_ext)
            self.assertEqual(proc.returncode, 1)
            out = self.parse_output(proc)
            self.assertEqual(error_codes(out["errors"]), {"file_type"})
            self.assertNotIn(canary, proc.stdout)

            missing = Path(tmp) / f"{canary}.ptui"
            proc = self.run_cli(missing)
            self.assertEqual(proc.returncode, 2)
            out = self.parse_output(proc)
            self.assertEqual(error_codes(out["errors"]), {"file_not_found"})
            self.assertNotIn(canary, proc.stdout)

            proc = self.run_cli(TEMPLATE, canary)
            self.assertEqual(proc.returncode, 2)
            out = self.parse_output(proc)
            self.assertEqual(error_codes(out["errors"]), {"usage_error"})
            self.assertNotIn(canary, proc.stdout)

            proc = self.run_cli()
            self.assertEqual(proc.returncode, 2)
            self.assertEqual(error_codes(self.parse_output(proc)["errors"]), {"usage_error"})

            unreadable = Path(tmp) / "dir.json"
            unreadable.mkdir()
            proc = self.run_cli(unreadable)
            self.assertEqual(proc.returncode, 2)
            self.assertEqual(error_codes(self.parse_output(proc)["errors"]), {"file_unreadable"})

    def test_file_level_failures_exit_one(self):
        with tempfile.TemporaryDirectory() as tmp:
            cases = [
                ("bom.ptui", b"\xef\xbb\xbf" + TEMPLATE.read_bytes(), "utf8_bom"),
                ("bad.ptui", b"\xff\xfe", "invalid_utf8"),
                ("big.json", TEMPLATE.read_bytes() + b" " * 4096, "file_too_large"),
                ("broken.json", b'{"apiVersion":1,', "json_invalid"),
            ]
            for name, raw, code in cases:
                with self.subTest(name=name):
                    path = Path(tmp) / name
                    path.write_bytes(raw)
                    proc = self.run_cli(path)
                    self.assertEqual(proc.returncode, 1)
                    out = self.parse_output(proc)
                    self.assertFalse(out["ok"])
                    self.assertEqual(error_codes(out["errors"]), {code})


class TemplateAndDocsTests(unittest.TestCase):
    def test_template_is_minimal_valid_harbor_pack(self):
        raw = TEMPLATE.read_bytes()
        self.assertFalse(raw.startswith(b"\xef\xbb\xbf"))
        self.assertLessEqual(len(raw), cp.MAX_FILE_BYTES)
        pack, errors = cp.validate_palette_bytes(raw)
        self.assertEqual(errors, [])
        self.assertEqual(pack, {
            "apiVersion": 1,
            "id": "harbor",
            "name": "港湾",
            "version": "1.0.0",
            "resources": {"dark": "#81C4EA", "light": "#225785"},
        })

    def test_validator_is_offline_stdlib_only(self):
        source = SCRIPT.read_text(encoding="utf-8")
        tree = ast.parse(source)
        roots = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                roots.update(alias.name.split(".")[0] for alias in node.names)
            elif isinstance(node, ast.ImportFrom) and node.module:
                roots.add(node.module.split(".")[0])
        self.assertLessEqual(roots, {"__future__", "json", "re", "sys", "pathlib"})
        for forbidden in ("urllib", "socket", "http.client", "requests", "subprocess", "ftplib"):
            self.assertNotIn(forbidden, source)
        self.assertEqual(cp.MAX_FILE_BYTES, 4096)
        self.assertEqual(cp.MAX_POST_BYTES, 8192)
        self.assertEqual(cp.MAX_PACKS, 12)
        self.assertEqual(
            cp.RESERVED_IDS,
            {"dark", "light", "cassette", "crimson", "sky", "default"},
        )
        self.assertEqual(cp.DARK_BACKGROUND, "#1f1c19")
        self.assertEqual(cp.LIGHT_BACKGROUND, "#faf7f0")
        self.assertEqual(cp.MIN_CONTRAST_RATIO, 4.5)

    def test_docs_cover_creator_workflow_and_contract(self):
        doc = DOC.read_text(encoding="utf-8")
        needles = [
            "THEME-1",
            "examples/palettes/harbor.ptui",
            "python scripts/check_palette.py",
            "python scripts/test_palette.py",
            "外观 → 自定义配色 → 导入 → 预览 → 安装 → 启用",
            "UTF-8",
            "BOM",
            "4096",
            "8192",
            "12",
            "#1f1c19",
            "#faf7f0",
            "4.5",
            "GET /api/settings/palettes",
            "POST /api/settings/palettes",
            '"revision": 0',
            '"active": ""',
            '"packs": []',
            '"action": "preview"',
            '"action": "install"',
            '"action": "select"',
            '"action": "remove"',
            "409",
            "dark",
            "light",
            "不做卡片绑定",
            "外部请求",
            "任意脚本",
            "任意样式",
            "不自动启用",
            "恢复默认",
            "退出码",
        ]
        for needle in needles:
            with self.subTest(needle=needle):
                self.assertIn(needle, doc)
        for reserved in ("cassette", "crimson", "sky", "default"):
            self.assertIn(reserved, doc)

    def test_docs_template_block_is_itself_a_valid_pack(self):
        doc = DOC.read_text(encoding="utf-8")
        blocks = []
        parts = doc.split("```json")
        for part in parts[1:]:
            if "```" in part:
                blocks.append(part.split("```", 1)[0])
        templates = [b for b in blocks if '"id": "harbor"' in b]
        self.assertTrue(templates, "docs/PALETTES.md must embed the harbor template JSON")
        pack, errors = cp.validate_palette_bytes(templates[0].encode("utf-8"))
        self.assertEqual(errors, [])
        self.assertEqual(pack["id"], "harbor")


if __name__ == "__main__":
    unittest.main(verbosity=2)
