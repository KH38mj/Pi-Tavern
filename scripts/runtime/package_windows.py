"""Build local-only x64 portable and application-update candidates from the reviewed B0 tree."""
import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import urllib.request
import zipfile

from runtime_common import iter_files, sha256_file, tree_digest, verify_runtime

ROOT = Path(__file__).resolve().parents[2]
VERSION = 'windows-x64/pi-1.3.0-node-22.21.0'
INPUT_MANIFEST = '30b218fbb92dd83086053da3d9d61dbd17817f8712c8537503280e3652f3d7c9'
NODE_LICENSE_URL = 'https://raw.githubusercontent.com/nodejs/node/v22.21.0/LICENSE'
NODE_LICENSE_SHA = 'e991d81497a85bb24fc6bffae0a3637a6accd6c6bc5ce1f2c5698bd555cf9d49'


def write_json(path, value):
    path.write_bytes((json.dumps(value, indent=2, sort_keys=True, ensure_ascii=False) + '\n').encode())


def prepare_runtime(source, target, license_file):
    if sha256_file(source / 'manifest.json') != INPUT_MANIFEST:
        raise ValueError('unreviewed input manifest')
    print("Checking pinned runtime...", flush=True)
    manifest = verify_runtime(source)
    if sha256_file(license_file) != NODE_LICENSE_SHA:
        raise ValueError('wrong Node license')
    # Never copy the probe, benchmark reports or user data. Verify the copy before use.
    print("Staging runtime...", flush=True)
    target.mkdir(parents=True)
    for sub in ('node', 'pi'):
        shutil.copytree(source / sub, target / sub)
    for rel in ('licenses.json', 'extensions/b0_probe_extension.ts'):
        (target / rel).parent.mkdir(exist_ok=True)
        shutil.copyfile(source / rel, target / rel)
    if tree_digest(target) != manifest['runtimeTree']:
        raise ValueError('unexpected runtime content or source changed during copy')
    (target / 'extensions/b0_probe_extension.ts').unlink()
    (target / 'extensions').rmdir()
    shutil.copyfile(license_file, target / 'node/LICENSE')
    licenses = json.loads((target / 'licenses.json').read_bytes())
    node = next(x for x in licenses['components'] if x['name'] == 'node')
    node.pop('note', None)
    node.update(licenseFiles=['node/LICENSE'], source=NODE_LICENSE_URL)
    licenses['sourceNote'] = 'Local Windows x64 candidate; see manifest.json for the pinned input.'
    lic = target / 'licenses.json'
    write_json(lic, licenses)
    manifest.update(inputManifestSHA256=INPUT_MANIFEST, trustedExtensions=[], runtimeTree=tree_digest(target))
    manifest['licenses'].update(size=lic.stat().st_size, sha256=sha256_file(lic))
    write_json(target / 'manifest.json', manifest)
    return manifest


def archive(root, dest):
    with zipfile.ZipFile(dest, 'x') as z:
        for path in iter_files(root):
            info = zipfile.ZipInfo(path.relative_to(root).as_posix())
            info.compress_type = zipfile.ZIP_DEFLATED
            with path.open('rb') as src, z.open(info, 'w') as out:
                shutil.copyfileobj(src, out)


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument('--out', required=True, type=Path, help='new output directory')
    ap.add_argument('--runtime', type=Path, default=ROOT / 'dist/runtime' / VERSION)
    ap.add_argument('--node-license', type=Path, help='offline copy of the official Node 22.21.0 LICENSE')
    args = ap.parse_args()
    out = args.out.resolve()
    if out.exists() or out.is_relative_to(args.runtime.resolve()):
        ap.error('choose a new directory outside the source runtime')
    out.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=out.parent) as work:
        root = Path(work) / 'app'
        root.mkdir()
        result = Path(work) / 'artifacts'
        result.mkdir()
        license_file = args.node_license
        if not license_file:
            license_file = Path(work) / 'LICENSE'
            with urllib.request.urlopen(NODE_LICENSE_URL, timeout=30) as src:
                license_file.write_bytes(src.read())
        exe = root / 'Pi-Tavern.exe'
        subprocess.run(['go', 'build', '-buildvcs=false', '-trimpath', '-ldflags', '-s -w -H windowsgui', '-o', str(exe), './cmd/pi-tavern'],
                       cwd=ROOT, env=dict(os.environ, CGO_ENABLED='0', GOOS='windows', GOARCH='amd64'), check=True)
        for lic in (ROOT / 'internal/webui/static/vendor').glob('LICENSE-*.txt'):
            shutil.copyfile(lic, root / lic.name)
        shutil.copyfile(ROOT / 'docs/WINDOWS_PORTABLE.md', root / 'README.md')
        update = result / 'Pi-Tavern-windows-x64-app-update.zip'
        archive(root, update)
        runtime = root / 'runtime' / VERSION
        manifest = prepare_runtime(args.runtime.resolve(), runtime, license_file)
        (root / 'runtime/active.txt').write_bytes((VERSION + '\n').encode())
        full = result / 'Pi-Tavern-windows-x64.zip'
        print("Compressing full package...", flush=True)
        archive(root, full)
        print('exe', sha256_file(exe), 'runtime', manifest['runtimeTree'])
        lines = [f'{sha256_file(p)}  {p.name}\n' for p in (full, update)]
        (result / 'SHA256SUMS.txt').write_bytes(''.join(lines).encode())
        result.rename(out)
        print(''.join(lines), end='')


if __name__ == '__main__':
    main()
