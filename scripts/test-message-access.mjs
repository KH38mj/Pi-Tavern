// Host, not sandbox: only native-channel receipts may authorize a redraw.
import assert from 'node:assert/strict';
import { webcrypto } from 'node:crypto';
const calls = [], notices = [], paints = [];
let click, frame, documentId, failure;
const current = () => ({sessionId:'a', generation:1, turnId:20, sourceVersion:'v1'});
const button = { closest:() => ({}), setAttribute(){}, addEventListener:(_,fn) => { click=fn; } };
globalThis.document = {getElementById:()=>button};
Object.defineProperty(globalThis,'navigator',{value:{userActivation:{isActive:true}}});
if (!globalThis.crypto) globalThis.crypto=webcrypto;
globalThis.window = {addEventListener(){}, __ptClaimMessageChannel:()=>async body=>{
  const p=JSON.parse(body); calls.push(p);
  if (p.action==='write' && failure) return {ok:false,status:409,json:async()=>({error:failure})};
  return {ok:true,json:async()=>({grantId:'g',expiresAt:Date.now()+60000,frameHandle:'f',
    page:{turnId:20,slot:1,revision:1,candidateId:'cB',selectionEpoch:2},
    receipt:{operationId:p.write?.operationId,revision:p.write?.baseRevision+1}})};
}};
const {setupMessageAccess}=await import('../internal/webui/static/message-access.js');
const access=setupMessageAccess({current, mount:(_,id)=>{documentId=id;return frame={};},
  notice:m=>notices.push(m), redraw:(...a)=>paints.push(a)});
try {
  await click({isTrusted:true});
  for(const [i,refresh] of ['none','affected','all'].entries()){
    const d={documentId,turnId:20,slot:1,baseRevision:i+1,action:'message.replace',valueJSON:'{}',reqId:`r${i}`,refresh};
    const result=await access.write(frame,d); assert.equal(result.ok,true);
    assert.deepEqual(await access.write(frame,d),result);
    assert.equal((await access.write(frame,{...d,valueJSON:'{"alt":1}'})).ok,false);
    assert.equal(calls.filter(c=>c.action==='write').length,i+1);
    const msg={documentId,operationId:result.operationId,turnId:20,refresh};
    for(const bad of [{documentId:'other'},{operationId:'other'},{turnId:4},{refresh:'invalid'}]) access.refresh(frame,{...msg,...bad});
    access.refresh({},msg);
    access.refresh(frame,msg);access.refresh(frame,msg);
  }
  assert.deepEqual(paints,[[20,'affected'],[20,'all']]);
  failure='revision_conflict';
  const r=await access.write(frame,{documentId,turnId:20,slot:1,baseRevision:4,action:'message.replace',valueJSON:'{}',reqId:'r4',refresh:'none'});
  assert.equal(r.error,failure);assert.equal(access.enabled(),false);assert.match(notices.at(-1),/版本/);
  console.log('PASS host replay, refresh scope, stale frame and revision conflict');
} finally {access.drop();}
