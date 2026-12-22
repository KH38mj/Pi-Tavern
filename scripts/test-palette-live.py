"""Run the palette picker in an isolated Edge or WebView2 lab, including a process restart."""
import argparse
import json
from pathlib import Path
from urllib.parse import urlsplit

from ptdev.lab import Lab, Browser, HOST, _terminate, discover, free_port, owns_port, wait_for

TEMPLATE = Path(__file__).resolve().parents[1] / 'examples/palettes/harbor.ptui'
ACCENT = "getComputedStyle(appShell).getPropertyValue('--accent').trim().toUpperCase()"


def restart(lab):
    args = [lab.binary, '--data-dir', lab.tmp / 'data']
    if lab.desktop:
        lab.browser.close()
    _terminate(lab.proc)
    if lab.desktop:
        port = free_port()
        lab.env['WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS'] = (
            f'--remote-debugging-port={port} --remote-debugging-address={HOST} --no-first-run '
            '--disable-background-networking --no-proxy-server')
        lab.proc = lab.viewer = lab.launch(*args)
        ws, lab.origin = wait_for(lab.proc, lambda: discover(lab.proc, port, True), 'desktop restart')
        lab.browser = lab.stack.enter_context(Browser(ws))
    else:
        port = urlsplit(lab.origin).port
        lab.proc = lab.launch(*args, '--web', f'{HOST}:{port}')
        wait_for(lab.proc, lambda: owns_port(lab.proc, port), 'web restart')
        lab.browser.call('Page.reload', ignoreCache=True)
    lab.browser.until('document.readyState === "complete" && !!document.querySelector("#paletteOverride")', 'restore after restart')


def upload(b, path):
    root = b.call('DOM.getDocument')['root']['nodeId']
    node = b.call('DOM.querySelector', nodeId=root, selector='#paletteFile')['nodeId']
    b.call('DOM.setFileInputFiles', nodeId=node, files=[str(path)])


def open_picker(b):
    b.js('btnAppearance.click(); btnPalettes.click()')
    b.until('paletteDialog.open && paletteFile.getBoundingClientRect().width', 'picker visible')


def run(lab, shots):
    def saved():
        return lab.api('settings/palettes')

    b = lab.browser
    lab.run('fixture', 'cafe')
    b.theme('dark')
    b.until("!!document.querySelector('iframe.inline-iframe-embed')", 'fixture iframe')
    b.js("window.chartFrame=document.querySelector('iframe.inline-iframe-embed');composerInput.value='test draft'")
    initial = saved()
    assert initial == {'revision': 0, 'active': '', 'packs': []}
    open_picker(b)
    upload(b, TEMPLATE)
    b.until('!palettePreview.hidden && !paletteInstall.disabled', 'preview')
    assert b.js("paletteDarkHex.textContent === '#81C4EA' && paletteLightHex.textContent === '#225785'")
    assert saved() == initial and not b.js('!!document.querySelector("#paletteOverride")')
    for w, h in [(360, 800), (1440, 900)]:
        b.call('Emulation.setDeviceMetricsOverride', width=w, height=h, mobile=False,
               deviceScaleFactor=b.js('devicePixelRatio') if lab.desktop else 1)
        b.until(f'innerWidth==={w} && paletteDialog.scrollWidth <= paletteDialog.clientWidth+1', 'picker fits')
        assert b.js("!getComputedStyle(paletteInstall).backgroundColor.endsWith(', 0)')"), "transparent install button"
        if shots:
            shots.mkdir(exist_ok=True, parents=True)
            (shots / f'preview-{w}.png').write_bytes(b.screenshot())
    b.js('paletteInstall.click()')
    b.until('!!paletteList.querySelector("button:not(:disabled)")', 'installed')
    assert saved()['active'] == '' and saved()['revision'] == 1
    b.js('paletteList.querySelector("button").click()')
    b.until(ACCENT + "==='#81C4EA'", 'dark color')
    active = saved()
    assert active['active'] == 'harbor' and active['revision'] == 2
    raw = TEMPLATE.read_text(encoding='utf-8')
    for i, text in enumerate([raw.replace('"harbor"', '"../invalid"'), raw.replace('"apiVersion": 1', '"apiVersion": 2'),
                              raw.replace('#81C4EA', 'url(https://invalid.invalid)'), raw.replace('"light":', '"css":"body{}","light":'),
                              raw.replace('"id":', '"id":"dupe","id":')]):
        path = lab.tmp / f'invalid{i}.ptui'
        path.write_text(text, encoding='utf-8')
        b.js("paletteStatus.dataset.kind='' ")
        upload(b, path)
        b.until("paletteStatus.dataset.kind==='error' && paletteInstall.disabled", 'reject invalid import')
        assert saved() == active and b.js(ACCENT) == '#81C4EA'
    b.js('paletteClose.click()')
    b.theme('light')
    b.until(ACCENT + "==='#225785'", 'light color')
    for theme in ('cassette', 'crimson', 'sky'):
        b.theme(theme)
        assert not b.js('!!document.querySelector("#paletteOverride")')
    b.theme('dark')
    b.until(ACCENT + "==='#81C4EA'", 'restore classic')
    assert b.js("composerInput.value==='test draft' && chartFrame.isConnected")
    restart(lab)
    b = lab.browser
    b.theme('dark')
    assert saved() == active and b.js(ACCENT) == '#81C4EA'
    open_picker(b)
    b.until('!paletteReset.disabled', 'reset ready')
    b.js('paletteReset.click()')
    b.until('!document.querySelector("#paletteOverride") && !paletteList.querySelector("button").disabled', 'reset')
    assert saved()['active'] == '' and len(saved()['packs']) == 1
    b.js('paletteList.querySelector("button").click()')
    b.until(ACCENT + "==='#81C4EA'", 're-select')
    b.js('paletteList.querySelector("button:last-child").click()')
    b.until('!document.querySelector("#paletteOverride") && !paletteList.querySelector("button")', 'uninstall')
    assert saved() == dict(initial, revision=5)
    print(json.dumps(dict(ok=True, desktop=lab.desktop, rejected=5, restart=True, uninstalled=True)))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--binary', required=True, type=Path)
    parser.add_argument('--desktop', action='store_true')
    parser.add_argument('--shots', type=Path)
    options = parser.parse_args()
    with Lab(options.binary, desktop=options.desktop) as session:
        run(session, options.shots)
