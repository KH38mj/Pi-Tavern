#!/usr/bin/env python3
"""Offline validator for THEME-1 v1 palette packs (.ptui or .json).

Usage:
  python scripts/check_palette.py examples/palettes/harbor.ptui

Reads one local file, validates strict JSON (duplicate keys rejected), the
fixed structure and WCAG contrast limits. Prints one ASCII-only, redacted JSON
document to stdout and never echoes file contents, paths or raw values.

Exit codes:
  0  valid palette pack; stdout is {"ok":true,"pack":{...}}
  1  palette file rejected (format, JSON, schema or contrast)
  2  command usage error, missing/unreadable file or internal error
"""
from __future__ import annotations

import json
import re
import sys
from pathlib import Path

API_VERSION = 1
MAX_FILE_BYTES = 4096
MAX_POST_BYTES = 8192
MAX_PACKS = 12
DARK_BACKGROUND = "#1f1c19"
LIGHT_BACKGROUND = "#faf7f0"
MIN_CONTRAST_RATIO = 4.5

RESERVED_IDS = frozenset({
    "dark",
    "light",
    "cassette",
    "crimson",
    "sky",
    "default",
})

ALLOWED_SUFFIXES = frozenset({".ptui", ".json"})
TOP_FIELDS = ("apiVersion", "id", "name", "version", "resources")
RESOURCE_FIELDS = ("dark", "light")
_ID_RE = re.compile(r"^[a-z][a-z0-9-]{0,31}$")
_VERSION_RE = re.compile(r"^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$")
_COLOR_RE = re.compile(r"^#[0-9A-Fa-f]{6}$")


class _DuplicateKey(Exception):
    pass


class _NonFinite(Exception):
    pass


def _reject_dupes(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise _DuplicateKey()
        obj[key] = value
    return obj


def _reject_constant(_token):
    raise _NonFinite()


def _error(code, field=None):
    item = {"code": code}
    if field is not None:
        item["field"] = field
    return item


def _valid_name(value):
    if type(value) is not str:
        return False
    if not (1 <= len(value) <= 32):
        return False
    if value[0] == " " or value[-1] == " ":
        return False
    for ch in value:
        point = ord(ch)
        if 0x4E00 <= point <= 0x9FFF:
            continue
        if ch.isascii() and (ch.isalnum() or ch == " " or ch == "-"):
            continue
        return False
    return True


def _channel_luminance(byte_value):
    channel = byte_value / 255.0
    if channel <= 0.04045:
        return channel / 12.92
    return ((channel + 0.055) / 1.055) ** 2.4


def relative_luminance(hex_color):
    digits = hex_color[1:]
    red = int(digits[0:2], 16)
    green = int(digits[2:4], 16)
    blue = int(digits[4:6], 16)
    return (
        0.2126 * _channel_luminance(red)
        + 0.7152 * _channel_luminance(green)
        + 0.0722 * _channel_luminance(blue)
    )


def contrast_ratio(foreground, background):
    first = relative_luminance(foreground)
    second = relative_luminance(background)
    lighter = max(first, second)
    darker = min(first, second)
    return (lighter + 0.05) / (darker + 0.05)


def _check_key_set(data, allowed, prefix, location, errors):
    for key in allowed:
        if key not in data:
            errors.append(_error("missing_field", prefix + key))
    allowed_lower = {key.lower() for key in allowed}
    for key in data:
        if key in allowed:
            continue
        if key.lower() in allowed_lower:
            errors.append(_error("field_case_variant", location))
        else:
            errors.append(_error("unknown_field", location))


def _validate_object(data):
    errors = []
    _check_key_set(data, TOP_FIELDS, "", "$", errors)

    if "apiVersion" in data:
        value = data["apiVersion"]
        if value is None:
            errors.append(_error("null_not_allowed", "apiVersion"))
        elif type(value) is not int or value != API_VERSION:
            errors.append(_error("invalid_api_version", "apiVersion"))

    if "id" in data:
        value = data["id"]
        if value is None:
            errors.append(_error("null_not_allowed", "id"))
        elif type(value) is not str:
            errors.append(_error("invalid_type", "id"))
        elif not _ID_RE.fullmatch(value):
            errors.append(_error("invalid_id", "id"))
        elif value in RESERVED_IDS:
            errors.append(_error("reserved_id", "id"))

    if "name" in data:
        value = data["name"]
        if value is None:
            errors.append(_error("null_not_allowed", "name"))
        elif type(value) is not str:
            errors.append(_error("invalid_type", "name"))
        elif not _valid_name(value):
            errors.append(_error("invalid_name", "name"))

    if "version" in data:
        value = data["version"]
        if value is None:
            errors.append(_error("null_not_allowed", "version"))
        elif type(value) is not str:
            errors.append(_error("invalid_type", "version"))
        elif not _VERSION_RE.fullmatch(value):
            errors.append(_error("invalid_version", "version"))

    valid_colors = {}
    if "resources" in data:
        resources = data["resources"]
        if resources is None:
            errors.append(_error("null_not_allowed", "resources"))
        elif type(resources) is not dict:
            errors.append(_error("invalid_type", "resources"))
        else:
            _check_key_set(
                resources, RESOURCE_FIELDS, "resources.", "resources", errors
            )
            for slot in RESOURCE_FIELDS:
                if slot not in resources:
                    continue
                field = "resources." + slot
                value = resources[slot]
                if value is None:
                    errors.append(_error("null_not_allowed", field))
                elif type(value) is not str:
                    errors.append(_error("invalid_type", field))
                elif not _COLOR_RE.fullmatch(value):
                    errors.append(_error("invalid_color", field))
                else:
                    valid_colors[slot] = value

    backgrounds = {
        "dark": DARK_BACKGROUND,
        "light": LIGHT_BACKGROUND,
    }
    for slot in RESOURCE_FIELDS:
        if slot not in valid_colors:
            continue
        if contrast_ratio(valid_colors[slot], backgrounds[slot]) < MIN_CONTRAST_RATIO:
            errors.append(_error("contrast_too_low", "resources." + slot))

    if errors:
        return None, errors
    return {
        "apiVersion": API_VERSION,
        "id": data["id"],
        "name": data["name"],
        "version": data["version"],
        "resources": {
            "dark": data["resources"]["dark"],
            "light": data["resources"]["light"],
        },
    }, []


def validate_palette_bytes(raw):
    """Return (canonical_pack, errors) for raw file bytes. Never echoes input."""
    if type(raw) is not bytes:
        return None, [_error("invalid_input")]
    if raw.startswith(b"\xef\xbb\xbf"):
        return None, [_error("utf8_bom")]
    if len(raw) > MAX_FILE_BYTES:
        return None, [_error("file_too_large")]
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return None, [_error("invalid_utf8")]
    try:
        data = json.loads(
            text,
            object_pairs_hook=_reject_dupes,
            parse_constant=_reject_constant,
        )
    except _DuplicateKey:
        return None, [_error("json_duplicate_key")]
    except _NonFinite:
        return None, [_error("json_non_finite_number")]
    except (json.JSONDecodeError, ValueError, RecursionError):
        return None, [_error("json_invalid")]
    if type(data) is not dict:
        return None, [_error("top_level_not_object")]
    return _validate_object(data)


def validate_palette_file(path_value):
    """Return (canonical_pack, errors, exit_code) for one local file path."""
    path = Path(path_value)
    if path.suffix not in ALLOWED_SUFFIXES:
        return None, [_error("file_type")], 1
    try:
        with path.open("rb") as handle:
            raw = handle.read(MAX_FILE_BYTES + 1)
    except FileNotFoundError:
        return None, [_error("file_not_found")], 2
    except OSError:
        return None, [_error("file_unreadable")], 2
    if len(raw) > MAX_FILE_BYTES:
        return None, [_error("file_too_large")], 1
    pack, errors = validate_palette_bytes(raw)
    if pack is None:
        return None, errors, 1
    return pack, errors, 0


def _emit(pack, errors, exit_code):
    if pack is not None and exit_code == 0:
        payload = {"ok": True, "pack": pack}
    else:
        payload = {"ok": False, "errors": errors}
    sys.stdout.write(json.dumps(payload, ensure_ascii=True, separators=(",", ":")) + "\n")
    return exit_code


def main(argv=None):
    args = list(sys.argv[1:] if argv is None else argv)
    if len(args) != 1 or args[0].startswith("-"):
        return _emit(None, [_error("usage_error")], 2)
    try:
        pack, errors, exit_code = validate_palette_file(args[0])
    except Exception:
        return _emit(None, [_error("internal_error")], 2)
    return _emit(pack, errors, exit_code)


if __name__ == "__main__":
    sys.exit(main())
