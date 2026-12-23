"""Exercise the public starter card using only an isolated Lab and loopback model."""
import argparse
import io
import json
from pathlib import Path

from ptdev.lab import Lab, Synthetic

CARD = Path(__file__).resolve().parents[1] / 'examples/cards/fog-harbor.json'


class DemoModel(Synthetic):
    def do_POST(self):
        raw = self.rfile.read(int(self.headers['Content-Length']))
        messages = json.loads(raw)['messages']
        self.server.lore = any('倒置的海图' in str(m['content']) for m in messages)
        self.server.prompt = any(m['role'] == 'user' and '纸上有没有水印' in str(m['content'])
                                 for m in messages)
        self.rfile = io.BytesIO(raw)
        super().do_POST()


def exercise(lab):
    original = CARD.read_bytes()
    lab.mock.RequestHandlerClass = DemoModel
    b = lab.browser
    b.until('!btnOpenSettings.disabled && startupStatus.hidden', 'startup')
    b.js('btnOpenSettings.click()')
    b.until('!settingsModal.hidden && cfgBaseUrl.value===' + json.dumps(lab.endpoint), 'settings')
    b.js('btnModeDirect.click(); btnFetchModels.click()')
    b.until('!btnFetchModels.disabled && cfgDefaultModel.value==="ptdev"', 'model')
    b.js('btnSaveSettings.click()')
    b.until('settingsModal.hidden', 'save')
    for event in ('dragEnter', 'dragOver', 'drop'):
        b.call('Input.dispatchDragEvent', type=event, x=411, y=266,
               data={'items': [], 'files': [str(CARD)], 'dragOperationsMask': 1})
    b.until('messageList.innerText.includes("铅笔芯断了")', 'first opening')
    assert b.js('breadcrumbCard.innerText==="林岚" && !messageList.innerText.includes("{{user}}")')
    card = next(c for c in lab.api('cards')['cards'] if c['name'] == '林岚')
    detail = lab.api('cards/detail?id=' + card['id'])
    assert len(detail['greetings']) == len(detail['worldbookEntries']) == 2

    def sessions():
        return [s['id'] for s in lab.api('sessions')['sessions'] if s['cardId'] == card['id']]

    def turns(sid):
        return lab.api('sessions/detail?id=' + sid)['turns']

    first, = sessions()
    b.js('btnNextGreeting.click()')
    b.until('messageList.innerText.includes("茶杯")', 'second opening')
    b.js('btnPrevGreeting.click()')
    b.until('messageList.innerText.includes("铅笔芯断了") && !composerInput.disabled', 'return')
    assert lab.mock.requests == 0 and len(sessions()) == 2
    b.js('composerInput.value="把信举到灯前，看看纸上有没有水印。";'
         'composerInput.dispatchEvent(new Event("input",{bubbles:true}))')
    b.until('!btnSend.disabled', 'send enabled')
    b.js('btnSend.click()')
    b.until('messageList.innerText.includes("synthetic response") && !composerInput.disabled', 'reply', 25)
    assert lab.mock.lore and lab.mock.prompt
    before = turns(first)
    assert [t['role'] for t in before] == ['assistant', 'user', 'assistant']
    b.js('Array.from(messageList.querySelectorAll("button")).find(x=>x.textContent==="从此处分支").click()')
    b.until('messageList.innerText.includes("铅笔芯断了") && !messageList.innerText.includes("synthetic response")',
            'branch')
    lengths = sorted(len(turns(sid)) for sid in sessions())
    assert lengths == [1, 1, 3] and turns(first) == before
    assert CARD.read_bytes() == original and lab.mock.requests == 1
    return dict(ok=True, desktop=lab.desktop, openings=2, lore=lab.mock.lore, turns=lengths, calls=1)


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', required=True)
    parser.add_argument('--desktop', action='store_true')
    args = parser.parse_args()
    with Lab(args.binary, args.desktop) as instance:
        print(json.dumps(exercise(instance)))
