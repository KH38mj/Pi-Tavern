"""Seed tier-2 records in an isolated DB, then check real provider requests, not the producer."""
import argparse
import runpy
import sqlite3
import tempfile
from pathlib import Path

m = runpy.run_path(str(Path(__file__).with_name('test-memory-history.py')))


def run(binary, runtime):
    mode = 'pi_rpc' if runtime else 'direct'
    with tempfile.TemporaryDirectory(prefix='ptdigest-') as tmp, m['capture_server']() as capture:
        root = Path(tmp)
        with m['open_fixture_db'](binary, root, runtime) as lab:
            settings = m['configure'](lab, mode, capture.endpoint())
            assert settings['effectiveRuntimeMode'] == mode
            if runtime:
                assert settings['pi']['source'] == 'bundled' and settings['pi']['available']
            sid = m['create_session'](lab, m['make_card'](lab), '二级提要', 65)
            chapters = m['rollup_chapters'](lab, sid, 3)
            assert [c['startFloor'] for c in chapters] == [1, 21, 41]
            baseline = m['chat_probe'](lab, capture, sid, 'BASE')
            assert all(baseline.count(marker) == 1 for marker in m['SUM_MARKERS'].values())
        db = sqlite3.connect(root / 'data' / 'pi-tavern.db')
        with db:
            for view, policy, text in [('player','v1','PTDIGESTOK'), ('other','v1','PTWRONGVIEW'), ('player','old','PTOLDPOLICY')]:
                row = db.execute('INSERT INTO chapter_digests(session_id,view,policy,summary) VALUES(?,?,?,?)', (sid,view,policy,text))
                db.executemany('INSERT INTO chapter_digest_sources(digest_id,chapter_id,seq) VALUES(?,?,?)',
                               [(row.lastrowid,c['id'],i+1) for i,c in enumerate(chapters[:2])])
        db.close()
        with m['open_fixture_db'](binary, root, runtime) as lab:
            text = m['chat_probe'](lab, capture, sid, 'TIER2')
            assert text.count('PTDIGESTOK') == 1 and text.count('PTMEMC3SUM') == 1
            assert not any(marker in text for marker in ('PTMEMC1SUM','PTMEMC2SUM','PTWRONGVIEW','PTOLDPOLICY'))
            assert all(text.count(m['FLOOR_MARKERS'][i]) == 1 for i in range(61,66))
            chapter = chapters[1]
            m['api'](lab, 'sessions/chapters/update', dict(sessionId=sid, chapterId=chapter['id'],
                     title=chapter['title'], summary='PTEDITEDSOURCE', pinned=True))
            after = m['chat_probe'](lab, capture, sid, 'EDIT')
            assert 'PTDIGESTOK' not in after and 'PTMEMC2SUM' not in after
            assert all(after.count(marker) == 1 for marker in ('PTMEMC1SUM','PTEDITEDSOURCE','PTMEMC3SUM'))
        print(mode, 'tier2=1 unchangedChapters=1 hotTurns=5 afterEdit=3')


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', type=Path, required=True)
    parser.add_argument('--runtime', type=Path)
    args = parser.parse_args()
    run(args.binary.resolve(), None)
    if args.runtime:
        run(args.binary.resolve(), args.runtime.resolve())
