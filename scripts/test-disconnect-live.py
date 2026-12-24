"""Drop terminal bytes on a real UI send; never synthesize a ledger response."""
import argparse
from pathlib import Path
import runpy
import threading
from ptdev.fixtures import open_fixture
from ptdev.lab import Lab

activity = runpy.run_path(str(Path(__file__).with_name('test-activity-live.py')))
composer = runpy.run_path(str(Path(__file__).with_name('test-catchup-live.py')))
mh = activity['MH']

# Pass the actual service stream to the UI, except for the final business frame.
# The first five status reads fail: recovery must retry only that GET.
CUT = r"""
window.probe={sends:0,reads:0,drops:0};
const original=window.fetch.bind(window);
window.fetch=async (path,options)=>{
  if(String(path).startsWith('/api/turn/transactions?')){
    if(probe.hold){probe.held++;throw new TypeError('read blocked during switch')}
    if(++probe.reads<=5)throw new TypeError('temporary outage');
  }
  const response=await original(path,options);
  if(path!=='/api/chat/stream')return response;
  ++probe.sends;
  let pending='';
  const cut=new TransformStream({transform(chunk,c){
    pending+=chunk;
    const frames=pending.split('\n\n');pending=frames.pop();
    for(const frame of frames){
      if(frame.includes('"type":"run_started"'))probe.started=JSON.parse(frame.slice(5)).runId;
      if(frame.includes('"type":"done"')||frame.includes('"type":"error"')){++probe.drops;c.terminate();return}
      c.enqueue(frame+'\n\n');
    }
  }});
  return new Response(response.body.pipeThrough(new TextDecoderStream()).pipeThrough(cut).pipeThrough(new TextEncoderStream()));
};true
"""


def run(args):
    with Lab(args.binary, desktop=args.desktop) as lab, activity['ActivityCapture']() as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            mh.configure(lab,'direct',server.endpoint())
            card = mh.make_card(lab)
            other = mh.create_session(lab,card,'隔离对照',3,tag='W4OTHER')
            sid = mh.create_session(lab,card,'断流核对',3,tag='W4READY')
            b=lab.browser
            b.call('Page.reload')
            open_fixture(b,dict(title='断流核对',marker='W4READY',name='reconnect'))
            b.js(CUT)
            for i,(marker,label,n) in enumerate([('PTACTOK','已补读',5),('PTACTFAIL','未提交',6)],1):
                server.expected=marker
                server.reset_count()
                composer['send_from_composer'](b,marker)
                if i==1:
                    b.until('probe.reads>=5','outage beyond original retry window',10)
                    assert b.js("btnSend.disabled && !composerInput.value"), 'unknown outcome unlocked resend'
                    b.js("composerInput.value='DO_NOT_SEND';composerForm.requestSubmit();true")
                b.until(f"probe.drops==={i} && cacheStatusBadge.textContent.includes('{label}')",'recover '+marker,15)
                assert b.js('probe.sends')==i and b.js('probe.reads')>=i+1
                assert server.count()==2, 'unexpected provider replay'
                assert activity['turn_count'](lab,sid)==n
                assert b.js("messageList.textContent.split('PTACTREPLY').length===2")
                assert 'PRIVATEVARSECRET' not in mh.api(lab,'sessions/detail?id='+sid)['session']['varsJson']
            for mode in ('switch','stop'):
                # Hold a real provider request after the tool has staged a variable.
                # Only block receipt reads; do not invent any status or terminal frames.
                server.waiting = threading.Event()
                release = server.release = threading.Event()
                server.expected='PTACTCANCEL'+mode
                server.reset_count()
                sends=b.js('probe.started=null;probe.hold=true;probe.held=0;probe.sends')
                try:
                    composer['send_from_composer'](b,server.expected)
                    assert server.waiting.wait(12), 'provider continuation not reached'
                    run_id=b.until('probe.started','cursor received before '+mode,8)
                    if mode=='switch':
                        for title,tag in [('隔离对照','W4OTHER'),('断流核对','W4READY')]:
                            b.js(f"[...document.querySelectorAll('.thread-title')].find(x=>x.textContent.trim()==='{title}').click();true")
                            b.until(f"messageList.textContent.includes('{tag}')",'navigate '+title,10)
                            if tag=='W4OTHER':
                                assert b.js('!btnSend.disabled && probe.held===0'), 'unrelated session locked'
                    else:
                        composer['trusted_click'](b,'#btnSend')
                    b.until('probe.held>=2','receipt lookup after '+mode,8)
                    assert b.js('btnSend.disabled'), 'unresolved send unlocked'
                    b.js("composerInput.value='DO_NOT_SEND';composerForm.requestSubmit();true")
                    b.until('probe.held>=3','resend blocked during '+mode,8)
                    assert b.js('probe.sends')==sends+1
                    b.js('probe.hold=false;true')
                    b.until("!btnSend.disabled && cacheStatusBadge.textContent.includes('未提交')",'revoked and unlocked '+mode,12)
                    rows=mh.api(lab,'turn/transactions?sessionId='+sid+'&runId='+run_id)['transactions']
                    assert len(rows)==1 and rows[0]['status']=='revoked' and rows[0]['seq']>1
                    assert activity['turn_count'](lab,other)==3 and server.count()==2
                    assert 'PRIVATEVARSECRET' not in mh.api(lab,'sessions/detail?id='+sid)['session']['varsJson']
                finally:
                    release.set()
            print('PASS disconnect desktop=%s submitted=4 dropped=2 recovered=1 revoked=3 switch=1 stop=1 replay=0'%args.desktop)
        finally:
            server.shutdown()


if __name__=='__main__':
    p=argparse.ArgumentParser()
    p.add_argument('--desktop',action='store_true')
    p.add_argument('--binary',type=Path,required=True)
    run(p.parse_args())
