"""601-turn, tier-two continuation using the real desktop send and loopback provider."""
import argparse
import importlib.util
from pathlib import Path
import re
import threading

spec = importlib.util.spec_from_file_location('catchup',Path(__file__).with_name('test-catchup-live.py'))
c = importlib.util.module_from_spec(spec)
spec.loader.exec_module(c)
c.FLOORS=601
c.CHUNK_TURNS=20
c.FLOOR_ROLES={i:('assistant' if i%2 else 'user') for i in range(1,602)}
c.floor_text=lambda i: f'PTCATCHF{i:03d} '+('story '*18)


def answer(text):
    if 'chapter_card' in text:
        info=c.parse_batch(text)
        return '<chapter_card><title>T</title><summary>CH%03d %s</summary></chapter_card>'%(info['first'],'abc '*(41 if info['first']==1 else 78))
    if '<digest>' in text:
        first=int(re.search(r'请合并以下第 #(\d+)',text)[1])
        return '<digest>DIGEST%03d</digest>'%first
    return c.MAIN_REPLY


def run(binary, runtime, calls):
    mode='pi_rpc' if runtime else 'direct'
    server=c.CaptureServer()
    server.answer=answer
    threading.Thread(target=server.serve_forever,daemon=True).start()
    try:
        with c.desktop_lab(binary,runtime) as lab:
            for _ in range(2):
                cfg=c.configure(lab,mode,server.endpoint())
            assert cfg['effectiveRuntimeMode']==mode
            if runtime:
                assert cfg['pi']['source']=='bundled' and cfg['pi']['available']
            sid=c.create_session(lab,c.make_card(lab))
            b=lab.browser
            b.call('Page.reload')
            b.until("document.readyState==='complete' && !!document.querySelector('#appShell')?.dataset.theme",'shell',30)
            c.open_fixture(b,{'name':'catchup','title':c.SESSION_TITLE,'marker':'PTCATCHF601'})
            c.open_memory_panel(b)
            c.wait_status(b,b.until,'尚未授权（默认关闭）','off')
            b.js(f'catchupCallsInput.value={calls};catchupTotalInputInput.value=150000;catchupWallSecondsInput.value=300;true')
            c.trusted_click(b,'#catchupTier2Input')
            c.trusted_click(b,'#btnCatchupGrant')
            c.wait_status(b,b.until,f'已授权：剩余 {calls} 次','grant')
            c.send_from_composer(b,c.SENT_FIRST)
            b.until("(cacheStatusBadge.textContent.startsWith('错误：')||document.body.innerText.includes('PTCATCHMAINREPLY'))",'continuation',320)
            records=server.snapshot()
            err=b.js("cacheStatusBadge.textContent.startsWith('错误：')?cacheStatusBadge.textContent.slice(0,140):''")
            rows=c.query_rows(lab.tmp/'data'/'pi-tavern.db','SELECT tier,batch_no FROM catchup_charges WHERE session_id=? ORDER BY batch_no',(sid,))
            print(mode,'calls',calls,'requests',len(records),'tier1',sum(r['tier']==1 for r in rows),'tier2',sum(r['tier']==2 for r in rows),'blocked',bool(err),flush=True)
            if calls==8:
                assert not rows and not records and '（calls）' in err,err
                return
            assert not err,err
            assert 1<len(rows)<=calls and len(records)==len(rows)+1
            assert any(r['tier']==2 for r in rows)
            chapters={}
            digests={}
            cursor=1
            for batch,req in zip(rows,records):
                text=req['text']
                assert c.SENT_FIRST not in text
                if batch['tier']==1:
                    src=c.parse_batch(text)
                    assert src['first']==cursor and len(src['blocks'])==20
                    for i,x in enumerate(src['blocks'],cursor):
                        assert x['floor']==i and x['content']==c.floor_text(i)
                    chapters[cursor]=f'CH{cursor:03d}'
                    cursor+=20
                else:
                    assert 'PTCATCHF' not in text
                    ids=[i for i,key in chapters.items() if key in text]
                    assert len(ids)==4 and ids==list(range(ids[0],ids[0]+80,20))
                    for i in ids:
                        del chapters[i]
                    digests[ids[0]]=f'DIGEST{ids[0]:03d}'
            final=records[-1]['text']
            assert final.count(c.SENT_FIRST)==1 and cursor<=596
            for key in list(chapters.values())+list(digests.values()):
                assert final.count(key)==1,key
            for i in range(1,602):
                assert final.count(f'PTCATCHF{i:03d}')==int(i>=cursor),i
            assert c.api(lab,'sessions/detail?id='+sid)['turns'][-1]['content']==c.MAIN_REPLY
    finally:
        server.shutdown()
        server.server_close()


if __name__=='__main__':
    p=argparse.ArgumentParser()
    p.add_argument('--binary',required=True,type=Path)
    p.add_argument('--runtime',type=Path)
    args=p.parse_args()
    for runtime in [None]+([args.runtime.resolve()] if args.runtime else []):
        for calls in (8,40):
            run(str(args.binary.resolve()),runtime,calls)
