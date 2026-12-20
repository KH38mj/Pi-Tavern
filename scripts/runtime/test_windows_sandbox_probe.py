from __future__ import annotations

import sys
import tempfile
import unittest
import zipfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from run_windows_sandbox_probe import build_archive, make_wsb  # noqa: E402


class WindowsSandboxProbeHelpersTests(unittest.TestCase):
    def test_build_archive_prefixes_runtime_tree(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "runtime"
            (root / "node").mkdir(parents=True)
            (root / "node" / "node.exe").write_bytes(b"node-bytes")
            (root / "manifest.json").write_text("{}", encoding="utf-8")
            archive = Path(tmp) / "out" / "runtime.zip"
            build_archive(root, archive)
            with zipfile.ZipFile(archive) as zf:
                names = sorted(zf.namelist())
                self.assertEqual(["runtime/manifest.json", "runtime/node/node.exe"], names)
                self.assertEqual(b"node-bytes", zf.read("runtime/node/node.exe"))

    def test_wsb_disables_networking_and_maps_folders(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            input_dir = Path(tmp) / "in"
            output_dir = Path(tmp) / "out"
            input_dir.mkdir()
            output_dir.mkdir()
            wsb = Path(tmp) / "probe.wsb"
            make_wsb(input_dir, output_dir, wsb)
            text = wsb.read_text(encoding="utf-8")
            self.assertIn("<Networking>Disable</Networking>", text)
            self.assertIn(str(input_dir.resolve()), text)
            self.assertIn(str(output_dir.resolve()), text)
            self.assertIn("windows_sandbox_probe.ps1", text)
            self.assertIn("<ReadOnly>true</ReadOnly>", text)
            self.assertIn("<ReadOnly>false</ReadOnly>", text)


if __name__ == "__main__":
    unittest.main()
