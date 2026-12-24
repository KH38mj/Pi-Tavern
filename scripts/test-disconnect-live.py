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
            print('PASS disconnect desktop=%s submitted=2 dropped=2 recovered=1 revoked=1 replay=0'%args.desktop)
        finally:
            server.shutdown()


if __name__=='__main__':
    p=argparse.ArgumentParser()
    p.add_argument('--desktop',action='store_true')
    p.add_argument('--binary',type=Path,required=True)
    run(p.parse_args())
