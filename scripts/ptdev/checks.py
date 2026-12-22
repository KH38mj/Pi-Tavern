"""End-to-end checks shared by the CLI and acceptance runs."""
import json
from .lab import LabError
from .cdp import THEMES


def stream_case(lab, fail=False):
    settings = lab.api('settings')
    if settings['effectiveRuntimeMode'] != 'direct' or settings['settings']['baseUrl'] != lab.endpoint:
        raise LabError('test requires the original mock endpoint')
    sid = lab.api('sessions', {'cardId':'__scratch__', 'title':'Synthetic stream', 'ephemeral':False})['session']['id']
    for hp in (10, 9):
        lab.api('sessions/vars', {'sessionId':sid, 'varsJson':json.dumps({'hp':hp}), 'source':'fixture'})
    events = []
    before = lab.mock.requests
    lab.mock.fail = fail
    try:
        with lab.request('chat/stream', {'sessionId':sid, 'content':'synthetic turn'}) as resp:
            for raw in resp:
                if raw.startswith(b'data: '):
                    data = raw[6:].strip()
                    events.append('[DONE]' if data == b'[DONE]' else json.loads(data)['type'])
    finally:
        lab.mock.fail = False
    turns = lab.api('sessions/detail?id='+sid)['turns']
    roles = [t['role'] for t in turns]
    audit = lab.api('turn/audit?sessionId='+sid)['audit']
    changes = lab.api('sessions/vars/events?sessionId='+sid)['events']
    end = 'error' if fail else 'done'
    ok = (events[-2:] == [end, '[DONE]'] and events.count('done') + events.count('error') == 1
          and 'delta' in events and lab.mock.requests == before+1 and len(changes) >= 2 and bool(audit)
          and roles == (['user'] if fail else ['user','assistant'])
          and (fail or turns[-1]['content'] == 'synthetic response'))
    return {'ok':ok, 'events':events, 'roles':roles, 'auditCount':len(audit), 'variableEvents':len(changes)}


def run_case(lab, name):
    if name == 'http':
        good = stream_case(lab)
        bad = stream_case(lab, True)
        return {'ok':good['ok'] and bad['ok'], 'success':good, 'injectedError':bad}
    if name == 'all':
        checks = {case:run_case(lab, case) for case in ('http','cafe','themes','swipes','long')}
        return {'ok':all(x['ok'] for x in checks.values()), 'checks':checks}
    if name == 'themes':
        if not lab.fixture or lab.fixture['name'] != 'cafe':
            lab.run('fixture','cafe')
        b = lab.browser
        b.js("window.__ptdevFrames = [...document.querySelectorAll('#messageList iframe')]; true")
        checked = []
        for theme in (*THEMES, 'dark'):
            state = lab.run('theme',theme)
            view = b.inspect()
            same = b.js("window.__ptdevFrames.length >= 2 && window.__ptdevFrames.every(f=>f.isConnected)")
            if (not state['ok'] or not same or view['layout']['theme'] != theme
                    or view['layout']['document']['overflow_x']):
                raise LabError('theme or frame continuity failed: '+theme)
            checked.append(theme)
        return {'ok':True, 'themes':checked}
    f = lab.run('fixture',name)
    if name == 'cafe':
        hud = lab.run('exercise','hud')
        return {'ok':hud['ok'], 'edit':hud['baseline'], 'stages':{k:v['observed'] for k,v in hud['stages'].items()},
                'snapshots':hud['historical_message_scope']['snapshotsUnchangedByLiveEdit']}
    floors = lab.browser.inspect()['floors']
    ok = floors['total'] == f['floors']
    if name == 'long':
        ok = ok and 0 < floors['mounted'] < 100 and floors['rows'][-1]['floor'] == f['floors']
    else:
        scope = lab.run('inspect', 'hud')['scopes']
        ok = ok and scope['swipeIndex'] == 1 and scope['candidateCount'] == 3
        marker = json.dumps(lab.fixture['swipeMarkers'][1])
        ok = ok and lab.browser.js(f"document.querySelector('#messageList').textContent.includes({marker})")
    return {'ok':ok, 'floors':floors['total'], 'mounted':floors['mounted']}
