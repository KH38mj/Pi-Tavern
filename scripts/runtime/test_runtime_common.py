from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from runtime_common import (  # noqa: E402
    ADAPTER_CONTRACT_VERSION,
    MANIFEST_NAME,
    MANIFEST_SCHEMA,
    RPC_PROTOCOL,
    median_max,
    package_license_id,
    sha256_file,
    tree_digest,
    verify_runtime,
)


def write(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def add_manifest(root: Path, *, extra_extension: dict | None = None) -> None:
    node = root / "node" / "node.exe"
    pkg = root / "pi" / "package.json"
    entry = root / "pi" / "dist" / "bundle" / "cli.js"
    lic = root / "licenses.json"
    tree = tree_digest(root, exclude=(MANIFEST_NAME,))
    manifest = {
        "schema": MANIFEST_SCHEMA,
        "os": "windows",
        "arch": "x64",
        "rpcProtocol": RPC_PROTOCOL,
        "adapterContractVersion": ADAPTER_CONTRACT_VERSION,
        "node": {"path": "node/node.exe", "size": node.stat().st_size, "sha256": sha256_file(node)},
        "pi": {
            "entryPath": "pi/dist/bundle/cli.js",
            "size": entry.stat().st_size,
            "sha256": sha256_file(entry),
            "packageJsonPath": "pi/package.json",
            "packageJsonSize": pkg.stat().st_size,
            "packageJsonSha256": sha256_file(pkg),
        },
        "licenses": {"path": "licenses.json", "size": lic.stat().st_size, "sha256": sha256_file(lic)},
        "trustedExtensions": ([extra_extension] if extra_extension else []),
        "runtimeTree": tree,
    }
    write(root / MANIFEST_NAME, json.dumps(manifest))


class RuntimeCommonTests(unittest.TestCase):
    def make_tree(self, root: Path) -> None:
        write(root / "node" / "node.exe", "synthetic node binary")
        write(root / "pi" / "package.json", '{"name":"synthetic-pi","version":"1.0.0"}')
        write(root / "pi" / "dist" / "bundle" / "cli.js", "console.log('cli')")
        write(root / "licenses.json", '{"components":[]}')
        write(root / "extensions" / "probe.ts", "export default function () {}")

    def test_tree_digest_ignores_manifest_but_detects_changes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.make_tree(root)
            first = tree_digest(root)
            write(root / MANIFEST_NAME, "{}")
            self.assertEqual(first, tree_digest(root))
            write(root / "pi" / "dist" / "bundle" / "cli.js", "changed")
            second = tree_digest(root)
            self.assertNotEqual(first["sha256"], second["sha256"])
            write(root / "extra.txt", "extra")
            self.assertNotEqual(second["sha256"], tree_digest(root)["sha256"])
            self.assertEqual(5, first["fileCount"])

    def test_verify_runtime_passes_then_rejects_tampering_and_escape(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "runtime"
            self.make_tree(root)
            ext = {
                "name": "b0-probe",
                "path": "extensions/probe.ts",
                "size": (root / "extensions" / "probe.ts").stat().st_size,
                "sha256": sha256_file(root / "extensions" / "probe.ts"),
            }
            add_manifest(root, extra_extension=ext)
            self.assertEqual("x64", verify_runtime(root)["arch"])

            # Adding a file after manifest creation breaks the full tree digest.
            write(root / "unlisted.txt", "surprise")
            with self.assertRaisesRegex(ValueError, "tree digest mismatch"):
                verify_runtime(root)

            # Rebuilding the manifest with an escaping extension path must still fail.
            outer = Path(tmp) / "outside.ts"
            write(outer, "outside")
            bad = dict(ext, path="../outside.ts")
            add_manifest(root, extra_extension=bad)
            # tree_digest excludes files outside the tree, so make the manifest digest valid.
            tree = tree_digest(root)
            manifest = json.loads((root / MANIFEST_NAME).read_text(encoding="utf-8"))
            manifest["runtimeTree"] = tree
            write(root / MANIFEST_NAME, json.dumps(manifest))
            with self.assertRaisesRegex(ValueError, "escapes runtime root"):
                verify_runtime(root)

    def test_median_max_and_license_shapes(self) -> None:
        self.assertEqual({"median": 2, "max": 3, "min": 1, "n": 3}, median_max([3, 1, 2]))
        self.assertEqual({"median": 2.5, "max": 4, "min": 1, "n": 4}, median_max([4, 1, 3, 2]))
        with self.assertRaises(ValueError):
            median_max([])
        self.assertEqual("MIT", package_license_id("MIT"))
        self.assertEqual("ISC", package_license_id({"type": "ISC"}))
        self.assertEqual("MIT OR Apache-2.0", package_license_id([{"type": "MIT"}, "Apache-2.0"]))
        self.assertEqual("UNKNOWN", package_license_id(None))


if __name__ == "__main__":
    unittest.main()
