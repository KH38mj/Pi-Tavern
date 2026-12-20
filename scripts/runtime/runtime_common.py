"""Shared helpers for the B0 bundled-runtime assemble and probe scripts."""

from __future__ import annotations

import hashlib
import json
from pathlib import Path
from typing import Any, Iterable

MANIFEST_SCHEMA = 1
MANIFEST_NAME = "manifest.json"
RPC_PROTOCOL = "jsonl-v1"
ADAPTER_CONTRACT_VERSION = 1


def sha256_file(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def iter_files(root: Path, exclude: Iterable[str] = ()) -> Iterable[Path]:
    excluded = {p.replace("\\", "/") for p in exclude}
    for path in sorted(root.rglob("*"), key=lambda p: p.relative_to(root).as_posix()):
        if not path.is_file():
            continue
        rel = path.relative_to(root).as_posix()
        if rel in excluded:
            continue
        yield path


def tree_digest(root: Path, exclude: Iterable[str] = (MANIFEST_NAME,)) -> dict[str, Any]:
    """Hash relative path, size and content of every file (order-independent input)."""
    digest = hashlib.sha256()
    count = 0
    total_bytes = 0
    for path in iter_files(Path(root), exclude):
        rel = path.relative_to(root).as_posix()
        size = path.stat().st_size
        digest.update(f"{sha256_file(path)}  {size}  {rel}\n".encode("utf-8"))
        count += 1
        total_bytes += size
    return {"sha256": digest.hexdigest(), "fileCount": count, "totalBytes": total_bytes}


def load_manifest(root: Path) -> dict[str, Any]:
    manifest_path = Path(root) / MANIFEST_NAME
    if not manifest_path.is_file():
        raise ValueError(f"missing {MANIFEST_NAME} in {root}")
    try:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    except json.JSONDecodeError as exc:
        raise ValueError(f"invalid {MANIFEST_NAME}: {exc}") from exc
    if manifest.get("schema") != MANIFEST_SCHEMA:
        raise ValueError(f"unsupported manifest schema: {manifest.get('schema')!r}")
    return manifest


def verify_runtime(root: Path) -> dict[str, Any]:
    """Verify all manifest-pinned files and the full tree digest. Raises ValueError."""
    root = Path(root).resolve()
    manifest = load_manifest(root)
    if manifest.get("rpcProtocol") != RPC_PROTOCOL:
        raise ValueError("unexpected RPC protocol in manifest")
    if manifest.get("adapterContractVersion") != ADAPTER_CONTRACT_VERSION:
        raise ValueError("unexpected adapter contract version in manifest")

    expected_tree = manifest.get("runtimeTree", {})
    actual_tree = tree_digest(root, exclude=(MANIFEST_NAME,))
    if actual_tree != expected_tree:
        raise ValueError(
            "runtime tree digest mismatch: "
            f"manifest={expected_tree} actual={actual_tree}"
        )

    checks = (
        ("node", manifest.get("node", {}).get("path"), manifest.get("node", {}).get("size"), manifest.get("node", {}).get("sha256")),
        ("pi package.json", manifest.get("pi", {}).get("packageJsonPath"), manifest.get("pi", {}).get("packageJsonSize"), manifest.get("pi", {}).get("packageJsonSha256")),
        ("pi entry", manifest.get("pi", {}).get("entryPath"), manifest.get("pi", {}).get("size"), manifest.get("pi", {}).get("sha256")),
        ("licenses", manifest.get("licenses", {}).get("path"), manifest.get("licenses", {}).get("size"), manifest.get("licenses", {}).get("sha256")),
    )
    for label, rel, size, expected_sha in checks:
        if not rel or not isinstance(size, int) or not expected_sha:
            raise ValueError(f"manifest missing {label} path/size/hash")
        path = (root / rel).resolve()
        try:
            path.relative_to(root)
        except ValueError as exc:
            raise ValueError(f"{label} path escapes runtime root: {rel}") from exc
        if not path.is_file():
            raise ValueError(f"{label} missing: {rel}")
        if path.stat().st_size != size:
            raise ValueError(f"{label} size mismatch")
        if sha256_file(path) != expected_sha:
            raise ValueError(f"{label} hash mismatch")

    for ext in manifest.get("trustedExtensions", []):
        rel = ext.get("path", "")
        path = (root / rel).resolve()
        try:
            path.relative_to(root)
        except ValueError as exc:
            raise ValueError(f"extension path escapes runtime root: {rel}") from exc
        if not path.is_file():
            raise ValueError(f"trusted extension missing: {rel}")
        if path.stat().st_size != ext.get("size") or sha256_file(path) != ext.get("sha256"):
            raise ValueError(f"trusted extension mismatch: {ext.get('name')}")
    return manifest


def package_license_id(value: Any) -> str:
    if isinstance(value, str) and value.strip():
        return value.strip()
    if isinstance(value, dict):
        kind = value.get("type")
        if isinstance(kind, str) and kind.strip():
            return kind.strip()
    if isinstance(value, list):
        parts = [package_license_id(item) for item in value]
        parts = [part for part in parts if part != "UNKNOWN"]
        if parts:
            return " OR ".join(parts)
    return "UNKNOWN"


def median_max(samples: list[float]) -> dict[str, float]:
    if not samples:
        raise ValueError("no samples")
    ordered = sorted(samples)
    mid = len(ordered) // 2
    median = ordered[mid] if len(ordered) % 2 else (ordered[mid - 1] + ordered[mid]) / 2
    return {"median": median, "max": ordered[-1], "min": ordered[0], "n": len(ordered)}
