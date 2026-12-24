"""Open the usage panel after a committed tool and a failed continuation."""
import argparse
import runpy
import threading
from pathlib import Path

from ptdev.fixtures import open_fixture
from ptdev.lab import Lab

fixture = runpy.run_path(str(Path(__file__).with_name('test-activity-live.py')))
MH = fixture['MH']


def run(args):
    with Lab(args.binary, desktop=args.desktop) as lab, fixture['ActivityCapture']() as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            MH.configure(lab, 'direct', server.endpoint())
            card = MH.make_card(lab)
            MH.create_session(lab, card, '隔离局', 5)  # turn IDs must not double as floor numbers
            sid = MH.create_session(lab, card, '活动面板', 1)
            assert fixture['chat'](lab, server, sid, 'PTACTOK')['has_done_event']
            assert fixture['chat'](lab, server, sid, 'PTACTFAIL')['has_error']
            server.reset_count()
            b = lab.browser
            open_fixture(b, dict(title='活动面板', name='activity', marker='PTACTFAIL'))
            b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();document.querySelector('.tab-btn[data-tab=memory]').click();true")
            b.until("memUsageList.querySelectorAll('.mem-activity-tool').length===2", 'tools in two groups')
            for width in (1440, 360):
                b.call('Emulation.setDeviceMetricsOverride', width=width, height=870, deviceScaleFactor=1, mobile=False)
                b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();for(const d of memUsageList.querySelectorAll('details'))d.open=true;window.__oldUsage = memUsageList.firstElementChild;btnRefreshUsage.click();memUsageList.scrollIntoView({block:'center'});true")
                # Wait for the explicit refresh to replace the DOM before testing its state.
                b.until("memUsageList.firstElementChild!==window.__oldUsage", 'usage refresh')
                b.until("Array.from(memUsageList.querySelectorAll('.mem-activity-tool-status')).filter(e=>e.checkVisibility()&&e.innerText.includes('已返回')).length===2", 'open tool result')
                rows = b.js("Array.from(memUsageList.querySelectorAll('.mem-activity'), e=>e.innerText)")
                assert len(rows) == 2 and all('已返回' in r for r in rows)
                assert '已撤销' in rows[0] and '变量更新' in rows[0] and '未绑定楼层' in rows[0]
                assert '已提交' in rows[1] and '世界书检索' in rows[1] and '第 3 楼' in rows[1]
                assert not any(s in ''.join(rows) for s in fixture['SENSITIVE'])
                assert b.js('memUsageList.scrollWidth<=memUsageList.clientWidth+1')
                if args.shots:
                    (args.shots / f'activity-{width}.png').write_bytes(b.screenshot())
            assert server.count() == 0
            print(f'activity desktop={args.desktop} committed=1 revoked=1 returned=2 widths=1440,360 refreshRequests=0')
        finally:
            server.shutdown()


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', type=Path, required=True)
    parser.add_argument('--desktop', action='store_true')
    parser.add_argument('--shots', type=Path)
    run(parser.parse_args())
