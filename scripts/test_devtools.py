"""Black-box DevTools lifecycle check. Requires Windows x64, Edge, Go and Python deps."""
import json
from pathlib import Path
import subprocess
import sys
import unittest

import psutil

CLI = Path(__file__).resolve().with_name('devtools.py')


class Lifecycle(unittest.TestCase):
    def call(self, *args, success=True):
        proc = subprocess.run([sys.executable, str(CLI), *args], stdout=subprocess.PIPE,
                              timeout=195, check=False)
        payload = json.loads(proc.stdout)
        self.assertEqual(proc.returncode, 0 if success else 1, payload)
        self.assertIs(payload['ok'], success)
        for key in (b'fixture-only', b'\"token\"', b'\"bridgeToken\"', b'PTDEV_SWIPE_', b'http://'):
            self.assertNotIn(key, proc.stdout)
        return payload

    def test_isolation_stop_and_failed_start(self):
        self.assertFalse(self.call('status')['running'], 'stop the existing lab first')
        self.call('start', '--binary', str(CLI.with_suffix('.missing')), success=False)
        self.assertFalse(self.call('status')['running'])
        self.call('start')
        try:
            root = CLI.parents[1] / 'dist' / 'ptdev'
            meta = json.loads((root/'running.json').read_bytes())
            supervisor = psutil.Process(meta['pid'])
            children = supervisor.children(recursive=True)
            app = next(p for p in children if p.name() == 'pi-tavern.exe')
            args = app.cmdline()
            temp = Path(args[args.index('--data-dir')+1]).parent
            self.assertTrue(temp.name.startswith('ptdev-'))
            self.assertTrue((temp/'data'/'pi-tavern.db').is_file())
            self.call('start', success=False)
            self.call('exercise','hud',success=False)
            self.call('fixture', 'cafe')
            self.assertEqual(self.call('inspect','hud')['backend']['sessionCoins'], 118)
            self.assertEqual(self.call('exercise','hud')['panel']['paintedCoins'], 125)
            self.call('theme','sky')
            self.assertEqual(self.call('inspect')['layout']['theme'], 'sky')
            self.call('errors')
            self.call('network')
            shot = CLI.parents[1] / self.call('screenshot')['file']
            self.assertEqual(shot.parent, root)
            self.assertTrue(shot.read_bytes().startswith(b'\x89PNG'))
            shot.unlink()
        finally:
            self.call('stop')
        self.assertFalse(temp.exists())
        self.assertFalse(supervisor.is_running())
        self.assertFalse(any(p.is_running() for p in children))
        self.assertFalse(self.call('stop')['running'])


if __name__ == '__main__':
    unittest.main()
