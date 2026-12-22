"""Pi-Tavern development CLI. Windows x64, synthetic data only."""
import argparse
from contextlib import contextmanager
import tempfile
import json
import os
from pathlib import Path
import subprocess
import sys
import time
import uuid

import psutil

from ptdev.checks import run_case
from ptdev.cdp import CDPTimeout, THEMES
from ptdev.fixtures import FIXTURE_NAMES
from ptdev.lab import Lab, LabError, OUT, ROOT, job_guard

READY = OUT / 'running.json'
CASES = (*FIXTURE_NAMES, 'themes', 'http', 'all')


def error(exc):
    # Never include subprocess, network, JS, file names, content or credentials.
    if isinstance(exc, LabError):
        return {'ok':False, 'error':str(exc)}
    if isinstance(exc, CDPTimeout):
        return {'ok':False, 'error':'browser wait timed out'}
    return {'ok':False, 'error':type(exc).__name__}


def publish(path, payload):
    tmp = path.with_suffix('.tmp')
    tmp.write_text(json.dumps(payload, allow_nan=False), encoding='utf8')
    tmp.replace(path)


def owner():
    try:
        state = json.loads(READY.read_bytes())
        pid = state['pid']
        proc = psutil.Process(pid)
        if pid > 0 and proc.create_time() == state['born']:
            return proc, str(uuid.UUID(state['id']))
    except (FileNotFoundError, ValueError, KeyError, psutil.NoSuchProcess):
        pass
    return None


@contextmanager
def build(binary):
    if binary:
        yield Path(binary).resolve(strict=True)
        return
    with tempfile.TemporaryDirectory(prefix='ptdev-build-') as temp:
        exe = Path(temp) / 'pi-tavern.exe'
        subprocess.run(['go', 'build', '-o', str(exe), './cmd/pi-tavern'],
                       env=dict(os.environ, CGO_ENABLED='0'), cwd=ROOT, check=True, stdout=sys.stderr)
        yield exe


def serve(binary, desktop, run_id):
    # A file mailbox keeps the control surface off the network, even on localhost.
    # One lock per checkout. Old mailbox files are never reused by a later run.
    import msvcrt
    job_guard()
    with (OUT/'owner.lock').open('a+b') as lock:
        lock.seek(0)
        try:
            msvcrt.locking(lock.fileno(), msvcrt.LK_NBLCK, 1)
        except OSError:
            raise LabError('already starting or running')
        proc = psutil.Process()
        stop_reply = None
        try:
            with build(binary) as exe, Lab(exe, desktop) as lab:
                publish(READY, {'id':run_id, 'pid':proc.pid, 'born':proc.create_time()})
                idle = time.monotonic()
                while time.monotonic() - idle < 1800 and lab.proc.poll() is None and lab.viewer.poll() is None:
                    req = next(OUT.glob(run_id+'-*.req'), None)
                    if req is None:
                        time.sleep(.1)
                        continue
                    reply = req.with_suffix('.reply')
                    try:
                        op, arg = json.loads(req.read_bytes())
                        if op == 'stop':
                            stop_reply = reply
                            break
                        result = lab.run(op, arg)
                    except Exception as exc:
                        result = error(exc)
                    finally:
                        req.unlink(missing_ok=True)
                    publish(reply, result)
                    idle = time.monotonic()
        finally:
            READY.unlink(missing_ok=True)
        if stop_reply:
            publish(stop_reply, {'ok':True,'running':False})


def command(op, arg=None):
    active = owner()
    if not active:
        if op in ('status','stop'):
            return {'ok':True, 'running':False}
        raise LabError('run start first')
    proc, run_id = active
    path = OUT / f'{run_id}-{uuid.uuid4()}.req'
    reply = path.with_suffix('.reply')
    publish(path, [op, arg])
    deadline = time.monotonic()+120
    while not reply.is_file():
        if not proc.is_running() or time.monotonic() > deadline:
            path.unlink(missing_ok=True)
            raise LabError('supervisor stopped or timed out')
        time.sleep(.05)
    data = json.loads(reply.read_bytes())
    reply.unlink()
    if op == 'stop':
        proc.wait(10)
    return data


def start(binary, desktop):
    if owner():
        raise LabError('already running; stop before starting another build')
    run_id = str(uuid.uuid4())
    flags = subprocess.CREATE_NEW_PROCESS_GROUP | subprocess.DETACHED_PROCESS
    failure = OUT / (run_id+'.failed')
    proc = subprocess.Popen([sys.executable, str(Path(__file__).resolve()), '_serve', str(binary), str(int(desktop)), run_id],
                            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                            creationflags=flags, cwd=ROOT)
    try:
        deadline = time.monotonic()+170
        while proc.poll() is None:
            state = owner()
            if state and state[1] == run_id and state[0].pid == proc.pid:
                return command('status')
            if time.monotonic() >= deadline:
                raise LabError('startup timed out')
            time.sleep(.1)
        if failure.is_file():
            result = json.loads(failure.read_bytes())
            failure.unlink()
            return result
        raise LabError('supervisor failed to start')
    except BaseException:
        proc.terminate()
        proc.wait(10)
        raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(required=True, dest='op')
    for op in ('start', 'test'):
        p = commands.add_parser(op)
        p.add_argument('--binary', type=Path, help='use a trusted local build; otherwise compile HEAD + working changes')
        p.add_argument('--desktop', action='store_true', help='WebView2 instead of headless Edge')
        if op == 'test':
            p.add_argument('arg', choices=CASES)
    for op in ('status','network','errors','screenshot','stop'):
        commands.add_parser(op)
    commands.add_parser('fixture').add_argument('arg', choices=FIXTURE_NAMES)
    commands.add_parser('theme').add_argument('arg', choices=THEMES)
    commands.add_parser('exercise').add_argument('arg', choices=['hud'])
    commands.add_parser('inspect').add_argument('arg', nargs='?', choices=['hud'])
    args = parser.parse_args()
    if os.name != 'nt':
        raise LabError('requires Windows x64')
    OUT.mkdir(parents=True, exist_ok=True)
    if args.op not in ('start','test'):
        return command(args.op, getattr(args, 'arg', None))
    if args.op == 'start' and owner():
        raise LabError('already running')
    if args.op == 'start':
        return start(args.binary.resolve(strict=True) if args.binary else '', args.desktop)
    with build(args.binary) as exe:
        job_guard()
        with Lab(exe, args.desktop) as lab:
            return run_case(lab, args.arg)


if __name__ == '__main__':
    if len(sys.argv) == 5 and sys.argv[1] == '_serve':
        run = str(uuid.UUID(sys.argv[4]))
        try:
            serve(sys.argv[2], bool(int(sys.argv[3])), run)
        except Exception as exc:
            publish(OUT/(run+'.failed'), error(exc))
            sys.exit(1)
        sys.exit(0)
    try:
        result = main()
    except Exception as exc:
        result = error(exc)
    print(json.dumps(result, allow_nan=False, separators=(',',':')))
    sys.exit(0 if result.get('ok') else 1)
