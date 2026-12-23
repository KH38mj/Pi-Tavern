"""Exercise the real memory panel, then inspect the provider's synthetic recall."""
import argparse
import json
import runpy
from pathlib import Path
from urllib.error import HTTPError
from ptdev.lab import Lab
from ptdev.fixtures import open_fixture

m = runpy.run_path(str(Path(__file__).with_name('test-memory-history.py')))


def run(args):
    with Lab(args.binary, desktop=args.desktop) as lab, m['capture_server']() as capture:
        m['configure'](lab, 'direct', capture.endpoint())
        title = '合成记忆修订'
        sid = m['create_session'](lab, m['make_card'](lab), title, 25)
        m['rollup_chapters'](lab, sid, 1)
        b = lab.browser
        open_fixture(b, dict(title=title, name='mem', marker=m['FLOOR_MARKERS'][25]))
        b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();document.querySelector('.tab-btn[data-tab=memory]').click();btnRefreshLongTerm.click();true")
        row = 'document.querySelector(".mem-longterm-item")'
        b.until(row + " && !!document.querySelector('.mem-usage-attempt')", "loaded ledger")
        b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();true")
        b.until(row + '?.checkVisibility() && !!document.querySelector(".mem-usage-attempt")', 'history and ledger', 8)
        path = 'memories?sessionId=' + sid
        first = m['api'](lab, path)['memories'][0]
        assert first['sourceChapterId'] and first['revision'] == 0
        b.js(row + ".querySelector('.mem-floor-jump').click();true")
        b.until("!!document.querySelector('.is-flash-target')", 'jump to source')

        def click(label, rev=0):
            b.js(f"Array.from({row}.querySelectorAll('button')).find(b=>b.innerText==='{label}').click();true")
            if rev:
                b.until(f"{row}?.innerText.includes('修订 {rev}')", label, 5)

        click('确认更正')
        b.js("document.querySelector('.mem-edit-content').value='PTNEWFACT 现在每天喝咖啡';document.querySelector('.mem-edit-reason').value='第 25 楼确认';true")
        click('保存更正', 1)
        click('锁定', 2)
        assert b.js(row + ".querySelector('.mem-longterm-actions').querySelectorAll('button').length") == 1
        try:
            m['api'](lab, 'memories', dict(sessionId=sid, id=first['id'], revision=1, action='hide'))
            raise AssertionError('stale revision accepted')
        except HTTPError as exc:
            assert exc.code == 409
        click('解锁', 3)
        click('本局隐藏', 4)
        assert not m['api'](lab, path + '&query=PTNEWFACT')['memories']
        click('恢复召回', 5)
        result = m['api'](lab, path)['memories'][0]
        assert result['history'][0]['content'] == first['content'] and result['history'][0]['reason'] == '第 25 楼确认'
        text = m['chat_probe'](lab, capture, sid, 'REVISED', 'PTNEWFACT')
        assert text.count('现在每天喝咖啡') == 1 and '第 25 楼确认' not in text
        b.js('btnRefreshLongTerm.click();true')
        b.until("!!document.querySelector('.mem-usage-recall')", 'recall reason')
        b.js(row + ".querySelector('details').open=true;true")
        for width in (1440, 360):
            b.call('Emulation.setDeviceMetricsOverride', width=width, height=870, deviceScaleFactor=1, mobile=False)
            b.js("if(appShell.classList.contains('right-collapsed'))btnToggleRight.click();memLongTermList.scrollIntoView({block:'center'});true")
            b.until(row + '?.checkVisibility()', 'visible panel')
            if args.shots:
                (args.shots / f'panel-{width}.png').write_bytes(b.screenshot())
            assert b.js('memLongTermList.scrollWidth<=memLongTermList.clientWidth+1 && memUsageList.scrollWidth<=memUsageList.clientWidth+1')
        click('撤销', 6)
        assert m['api'](lab, path)['memories'][0]['content'] == first['content']
        print(json.dumps(dict(desktop=args.desktop, edits=6, conflict=409, widths=[1440, 360], recall=True)))


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--binary', type=Path, required=True)
    parser.add_argument('--desktop', action='store_true')
    parser.add_argument('--shots', type=Path)
    run(parser.parse_args())
