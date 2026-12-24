"""Synthetic desktop rule actions, visible projection, Web denial and SQL evidence."""
import argparse
import json
from pathlib import Path
import runpy
import sqlite3
from contextlib import closing

from ptdev.fixtures import open_fixture
from ptdev.lab import Lab

HERE = Path(__file__).parent
MH = runpy.run_path(str(HERE/'test-activity-live.py'))['MH']
click = runpy.run_path(str(HERE/'test-catchup-live.py'))['trusted_click']


def run(args):
    with Lab(args.binary, desktop=args.desktop) as lab:
        card = MH.make_card(lab)
        sid = MH.create_session(lab, card, '世界测试', 1)
        b = lab.browser
        open_fixture(b, dict(title='世界测试', name='world', marker='PTMEMF001'))
        b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click(); document.querySelector('.tab-btn[data-tab=diff]').click();true")
        b.until('!panelDiff.hidden', 'variable drawer')
        assert b.js("typeof window.__ptClaimCatchup==='undefined'")
        res = b.js("fetch('/api/sessions/world',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({action:'status',sessionId:"+json.dumps(sid)+"})}).then(r=>r.status)")
        assert res == 403, res
        if not args.desktop:
            assert b.js('worldPanel.hidden')
            print('Web: hidden, direct status=403')
            return
        b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();true")
        click(b, '#worldPanel summary')
        ready = "!worldPanel.querySelector('.world-apply').disabled"
        b.until(ready, 'world status')
        with closing(sqlite3.connect((lab.tmp/'data/pi-tavern.db').as_uri()+'?mode=ro', uri=True)) as db:
            def count():
                return db.execute('SELECT count(*) FROM world_event WHERE session_id=?', (sid,)).fetchone()[0]

            def baseline():
                return db.execute('SELECT vars_json, content, state_json FROM sessions s JOIN turns t ON s.id=t.session_id WHERE s.id=?', (sid,)).fetchall()

            before = baseline()
            assert before and count() == 0
            b.js("worldPanel.querySelector('.world-apply').click();true")
            assert count() == 0
            for n, (rule, subject, amount) in enumerate([
                ('letter.left', '北境', 0), ('letter.left', '王都', 0), ('letter.returned', '王都', 0),
                ('task.scheduled', '采购', 60), ('task.scheduled', '巡夜', 180),
                ('task.cancelled', '巡夜', 0), ('item.changed', '邮票', 3), ('clock.advance', '', 4320)
            ], 1):
                b.js('''(()=>{const [r,s,a]=worldPanel.querySelectorAll('.world-input');
                    const [rule,subject,amount]=%s; r.value=rule;r.dispatchEvent(new Event('change'));
                    s.value=subject;a.value=amount;return true})()''' % json.dumps([rule, subject, amount]))
                click(b, '#worldPanel .world-apply')
                b.until(ready+" && worldPanel.querySelector('.world-status').textContent.includes('版本 %d ')" % n, rule, 7)
                assert count() == n
            text = b.js('worldPanel.innerText')
            for part in ['信件送达 北境 · 第 2880 分钟', '任务到期 采购 · 第 60 分钟', '邮票 × 3', '巡夜 · 已取消', '王都 · 已取消']:
                assert part in text, part
            assert '信件送达 王都' not in text and baseline() == before
            for width in (1440, 360):
                b.call('Emulation.setDeviceMetricsOverride', width=width, height=930, deviceScaleFactor=1, mobile=False)
                b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();worldPanel.scrollIntoView({block:'start'});true")
                b.until('worldPanel.clientWidth>0 && worldPanel.scrollWidth<=worldPanel.clientWidth+1', 'world layout')
                if args.shots:
                    (args.shots/f'world-{width}.png').write_bytes(b.screenshot())
            click(b, '#worldPanel .world-head button')
            b.until(ready, 'refreshed')
            assert count() == 8 and lab.mock.requests == 0
            print('WebView2: 6 actions / 8 commits, 2 settlements, 2 cancellations, 1440/360, requests=0')


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', type=Path, required=True)
    parser.add_argument('--desktop', action='store_true')
    parser.add_argument('--shots', type=Path)
    run(parser.parse_args())
