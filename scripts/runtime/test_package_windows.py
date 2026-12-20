import tempfile
import unittest
from pathlib import Path
import zipfile
from unittest.mock import patch

import package_windows as pkg
from test_runtime_common import add_manifest, write


class PortableTests(unittest.TestCase):
    def test_probe_removed_and_license_verified(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root, dest = base / 'input', base / 'result'
            for name in ['node/node.exe', 'pi/package.json', 'pi/dist/bundle/cli.js', 'extensions/b0_probe_extension.ts']:
                write(root / name, 'fixture')
            write(root / 'licenses.json', '{"components":[{"name":"node"}]}')
            add_manifest(root)
            lic = base / 'LICENSE'
            write(lic, 'fixture license')
            with self.assertRaisesRegex(ValueError, 'unreviewed'):
                pkg.prepare_runtime(root, dest, lic)
            with patch.object(pkg, 'INPUT_MANIFEST', pkg.sha256_file(root / 'manifest.json')):
                with self.assertRaisesRegex(ValueError, 'license'):
                    pkg.prepare_runtime(root, dest, lic)
                with patch.object(pkg, 'NODE_LICENSE_SHA', pkg.sha256_file(lic)):
                    manifest = pkg.prepare_runtime(root, dest, lic)
                    self.assertEqual(manifest['trustedExtensions'], [])
                    pkg.archive(dest, base / 'full.zip')
                    with zipfile.ZipFile(base / 'full.zip') as z:
                        self.assertEqual(z.read('node/LICENSE'), lic.read_bytes())
                        self.assertFalse(any('probe' in name for name in z.namelist()))
                    write(root / 'data/secret', 'must not ship')
                    with self.assertRaisesRegex(ValueError, 'digest mismatch'):
                        pkg.prepare_runtime(root, base / 'bad', lic)
