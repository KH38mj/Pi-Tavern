#!/usr/bin/env python3
"""Assemble the B0 standalone Node + Pi runtime tree from pinned inputs.

This is a build-time tool. It copies inputs into a separate output tree and
writes a manifest with hashes. It never writes to the input Node/Pi installs,
never reads personal provider profiles or credentials, and never commits output.
"""

from __future__ import annotations

import argparse
import json
import os
import platform
import shutil
import subprocess
import sys
from pathlib import Path
from typing import Any

sys.path.insert(0, str(Path(__file__).resolve().parent))
from runtime_common import (  # noqa: E402
    ADAPTER_CONTRACT_VERSION,
    MANIFEST_NAME,
    MANIFEST_SCHEMA,
    RPC_PROTOCOL,
    package_license_id,
    sha256_file,
    tree_digest,
    verify_runtime,
)

HERE = Path(__file__).resolve().parent
EXTENSION_SOURCE = HERE / "b0_probe_extension.ts"
PI_LICENSE_SOURCE = HERE / "licenses" / "pi-LICENSE.txt"
DEFAULT_OUT = HERE.parent.parent / "dist" / "runtime" / "windows-x64" / "pi-1.3.0-node-22.21.0"
LICENSE_FILE_RE = ("license", "licence", "copying", "notice")


def write_json(path: Path, value: Any) -> None:
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def read_package_json(path: Path) -> dict[str, Any]:
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise SystemExit(f"cannot read package.json at {path}: {exc}") from exc


def node_version(node_exe: Path) -> str:
    proc = subprocess.run([str(node_exe), "--version"], capture_output=True, text=True, timeout=20)
    if proc.returncode != 0:
        raise SystemExit(f"node --version failed ({proc.returncode}): {proc.stderr.strip()}")
    return proc.stdout.strip().lstrip("v")


def collect_components(root: Path, node_exe: Path, node_ver: str, pi_dir: Path, pi_pkg: dict[str, Any]) -> list[dict[str, Any]]:
    def component(pkg_dir: Path, rel_dir: str, pkg: dict[str, Any]) -> dict[str, Any]:
        files = sorted(
            p.relative_to(root).as_posix()
            for p in pkg_dir.iterdir()
            if p.is_file() and p.name.lower().startswith(LICENSE_FILE_RE)
        )
        return {
            "name": pkg.get("name") or rel_dir,
            "version": pkg.get("version") or "UNKNOWN",
            "license": package_license_id(pkg.get("license", pkg.get("licenses"))),
            "path": rel_dir,
            "licenseFiles": files,
        }

    components: list[dict[str, Any]] = [
        {
            "name": "node",
            "version": node_ver,
            "license": "MIT",
            "path": node_exe.relative_to(root).as_posix(),
            "licenseFiles": [],
            "note": "Local official Node install input did not include a LICENSE file; add the official LICENSE during release packaging.",
        },
        component(pi_dir, "pi", pi_pkg),
    ]

    def scan_nested(node_modules: Path) -> None:
        if not node_modules.is_dir():
            return
        for entry in sorted(node_modules.iterdir(), key=lambda p: p.name.lower()):
            if entry.name.startswith(".") or not entry.is_dir():
                continue
            candidates = [entry]
            if entry.name.startswith("@"):
                candidates = [c for c in sorted(entry.iterdir(), key=lambda p: p.name.lower()) if c.is_dir()]
            for pkg_dir in candidates:
                pkg_json = pkg_dir / "package.json"
                if not pkg_json.is_file():
                    continue
                pkg = read_package_json(pkg_json)
                components.append(component(pkg_dir, pkg_dir.relative_to(root).as_posix(), pkg))
                scan_nested(pkg_dir / "node_modules")

    scan_nested(pi_dir / "node_modules")
    return components


def assemble(node_exe: Path, pi_dir: Path, out: Path, expect_node: str, expect_pi: str, force: bool) -> dict[str, Any]:
    if os.name != "nt" or platform.machine().lower() not in ("amd64", "x86_64"):
        raise SystemExit("B0 assembly targets Windows x64 only")
    node_exe = node_exe.resolve()
    pi_dir = pi_dir.resolve()
    out = out.resolve()
    if not node_exe.is_file():
        raise SystemExit(f"node.exe not found: {node_exe}")
    if not (pi_dir / "package.json").is_file() or not (pi_dir / "dist" / "bundle" / "cli.js").is_file():
        raise SystemExit(f"not a Pi package directory with bundle CLI: {pi_dir}")
    if not EXTENSION_SOURCE.is_file() or not PI_LICENSE_SOURCE.is_file():
        raise SystemExit("missing trusted probe extension or Pi license asset")
    # Refuse to overwrite inputs or an arbitrary pre-existing directory without --force.
    for input_path in (node_exe, pi_dir):
        if out == input_path or input_path in out.parents:
            raise SystemExit("output directory must not be inside an input")
    if out.exists():
        if not force:
            raise SystemExit(f"output exists (use --force to replace): {out}")
        shutil.rmtree(out)

    actual_node = node_version(node_exe)
    if actual_node != expect_node.lstrip("v"):
        raise SystemExit(f"unexpected Node version: {actual_node} (expected {expect_node})")
    pi_pkg = read_package_json(pi_dir / "package.json")
    actual_pi = str(pi_pkg.get("version", ""))
    if actual_pi != expect_pi.lstrip("v"):
        raise SystemExit(f"unexpected Pi version: {actual_pi} (expected {expect_pi})")
    pi_entry_rel = pi_pkg.get("bin", {}).get("pi")
    if not isinstance(pi_entry_rel, str) or not (pi_dir / pi_entry_rel).is_file():
        raise SystemExit("Pi package has no usable bin.pi entry")

    out.mkdir(parents=True)
    node_rel = "node/node.exe"
    (out / "node").mkdir()
    shutil.copy2(node_exe, out / node_rel)

    pi_out = out / "pi"
    # Copy the complete npm package (dist, node_modules, docs, licenses) without
    # consulting any user configuration or package registry.
    shutil.copytree(pi_dir, pi_out, symlinks=False)
    shutil.copy2(PI_LICENSE_SOURCE, pi_out / "LICENSE")

    ext_out = out / "extensions" / "b0_probe_extension.ts"
    ext_out.parent.mkdir(parents=True)
    shutil.copy2(EXTENSION_SOURCE, ext_out)
    ext_rel = ext_out.relative_to(out).as_posix()

    licenses = {
        "schema": 1,
        "sourceNote": "B0 local pinned inputs; see components for package.json license metadata and bundled license files.",
        "components": collect_components(out, out / node_rel, actual_node, pi_out, pi_pkg),
    }
    licenses_path = out / "licenses.json"
    write_json(licenses_path, licenses)

    entry_path = pi_out / pi_entry_rel
    pi_pkg_out = pi_out / "package.json"
    ext_sha = sha256_file(ext_out)
    ext_size = ext_out.stat().st_size
    manifest = {
        "schema": MANIFEST_SCHEMA,
        "os": "windows",
        "arch": "x64",
        "rpcProtocol": RPC_PROTOCOL,
        "adapterContractVersion": ADAPTER_CONTRACT_VERSION,
        "node": {
            "version": actual_node,
            "path": node_rel,
            "size": (out / node_rel).stat().st_size,
            "sha256": sha256_file(out / node_rel),
            "license": "MIT",
        },
        "pi": {
            "name": pi_pkg.get("name"),
            "version": actual_pi,
            "entryPath": entry_path.relative_to(out).as_posix(),
            "size": entry_path.stat().st_size,
            "sha256": sha256_file(entry_path),
            "packageJsonPath": pi_pkg_out.relative_to(out).as_posix(),
            "packageJsonSize": pi_pkg_out.stat().st_size,
            "packageJsonSha256": sha256_file(pi_pkg_out),
            "declaredDependencies": pi_pkg.get("dependencies", {}),
            "license": package_license_id(pi_pkg.get("license")),
        },
        "trustedExtensions": [
            {
                "name": "b0-probe",
                "path": ext_rel,
                "size": ext_size,
                "sha256": ext_sha,
                "purpose": "B0 load probe only; no filesystem, network or shell access",
            }
        ],
        "licenses": {
            "path": "licenses.json",
            "size": licenses_path.stat().st_size,
            "sha256": sha256_file(licenses_path),
        },
        "runtimeTree": tree_digest(out, exclude=(MANIFEST_NAME,)),
    }
    write_json(out / MANIFEST_NAME, manifest)
    verify_runtime(out)
    return manifest


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--node-exe", type=Path, help="Pinned Node.js executable input")
    parser.add_argument("--pi-package-dir", type=Path, help="Pinned @earendil-works/pi-coding-agent package directory input")
    parser.add_argument("--out", type=Path, default=DEFAULT_OUT, help="Runtime output directory (ignored by git)")
    parser.add_argument("--expect-node", default="22.21.0")
    parser.add_argument("--expect-pi", default="1.3.0")
    parser.add_argument("--force", action="store_true", help="Replace an existing output directory")
    parser.add_argument("--verify", type=Path, metavar="DIR", help="Only verify an existing runtime directory")
    args = parser.parse_args()

    if args.verify:
        try:
            manifest = verify_runtime(args.verify)
        except ValueError as exc:
            raise SystemExit(f"VERIFY FAILED: {exc}")
        print(json.dumps({"verified": str(args.verify), "manifest": manifest}, ensure_ascii=False, indent=2))
        return 0
    if not args.node_exe or not args.pi_package_dir:
        parser.error("--node-exe and --pi-package-dir are required for assembly")
    manifest = assemble(args.node_exe, args.pi_package_dir, args.out, args.expect_node, args.expect_pi, args.force)
    digest = sha256_file(args.out / MANIFEST_NAME)
    print(json.dumps({
        "out": str(args.out),
        "manifestSha256": digest,
        "runtimeTree": manifest["runtimeTree"],
        "node": manifest["node"]["version"],
        "pi": manifest["pi"]["version"],
        "extension": manifest["trustedExtensions"][0]["name"],
    }, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
