#!/usr/bin/env python3
"""Run vision, Pi thinking and FIFO/inbox qualification on a disposable real daemon."""
from pathlib import Path
import json, urllib.request as net, urllib.error as errors, time,sys,os
import argparse
parser=argparse.ArgumentParser(description=__doc__)
parser.add_argument('gate',choices=['vision','scheduler'])
parser.add_argument('--data',type=Path,required=True)
parser.add_argument('--port',type=int,required=True)
parser.add_argument('--model',required=True)
parser.add_argument('--worker',help='Master-owned qualification worker created by verify-v3-provider.py')
args=parser.parse_args()
data=args.data
token=(data/'admin-token').read_text().strip()
def api(route,body=None,method=None,*,raw=False,headers=None):
 req=net.Request(f'http://127.0.0.1:{args.port}/api/v1/'+route,data=(json.dumps(body).encode() if body is not None and not isinstance(body,bytes) else body),method=method,headers={'Authorization':'Bearer '+token,'Content-Type':'application/json',**(headers or {})})
 try:
  with net.urlopen(req,timeout=110) as r:
   b=r.read()
   return (b if raw else json.loads(b) if b else None)
 except errors.HTTPError as e: raise RuntimeError((e.code,route,e.read(800).decode())) from None

if args.gate=="vision":
    import struct,zlib,secrets
    model=args.model
    p=next(p for p in api('models') if p['id']==model)
    assert p['upstream_model']==model and p['id']==model
    api('models/'+model,{'supports_vision':True,'supports_thinking':True},'PATCH')
    t=api('tasks',{'name':'V3 vision and thinking '+secrets.token_hex(4),'engine':'pi','model_id':model,'thinking_level':'low','network':'offline','nodes':[{'name':'image','level':'L1'}]})
    path='tasks/'+t['id']
    colors={'RED':(230,0,0),'BLUE':(0,0,230),'GREEN':(0,210,0),'YELLOW':(230,230,0)}
    first,second=__import__('random').sample(sorted(colors),2)
    def chunk(t,b):return struct.pack('>I',len(b))+t+b+struct.pack('>I',zlib.crc32(t+b)&0xffffffff)
    row=b'\0'+bytes(colors[first])*128+bytes(colors[second])*128
    png=b'\x89PNG\r\n\x1a\n'+chunk(b'IHDR',struct.pack('>2I5B',256,128,8,2,0,0,0))+chunk(b'IDAT',zlib.compress(row*128))+chunk(b'IEND',b'')
    try:
     att=api(path+'/attachments',png,headers={'Content-Type':'image/png'})
     assert api(path+'/attachments/'+att['id'],raw=True)==png
     print('task',t['id'],'uploaded',att,'pixels',first,second,flush=True)
     api(path+'/prompt',{'text':'Read the attached image. Reply with only the two color names in English, left first, right second. Do not use any tools.','attachment_ids':[att['id']]})
     before=api(path)
     api(path,{'thinking_level':'medium'},'PATCH')
     assert api(path)['thinking_level']=='medium'
     print('live Pi thinking acknowledgement',before['state'],'low -> medium',flush=True)
     cursor=0;reply=''
     for _ in range(200):
      for ev in api(path+'/events?since_seq='+str(cursor)):
       cursor=ev['seq'];d=ev['data']
       if ev['kind']=='agent.raw' and d.get('type')=='message_end' and d.get('message',{}).get('role')=='assistant':
        m=d['message'];reply=' '.join(part.get('text','') for part in m.get('content',[]) if part.get('type')=='text');print('model',m.get('model'),'stop',m.get('stopReason'),'usage',m.get('usage'),'answer',reply[:200],'error',str(m.get('errorMessage',''))[:200],flush=True)
      if api(path)['state'] in ('FAILED','PAUSED','IDLE'):break
      time.sleep(.5)
     assert first in reply.upper() and second in reply.upper() and reply.upper().find(first)<reply.upper().find(second), 'color challenge failed'
     print('PASS actual Pi image recognition and live thinking change',flush=True)
    finally:
     if api(path)['state']=='RUNNING':api(path+'/interrupt',{})
     api(path+'/release',{})
     api('models/'+model,{'supports_vision':p['supports_vision'],'supports_thinking':p['supports_thinking']},'PATCH')
else:
    assert args.worker
    import subprocess,secrets,sqlite3,datetime
    run=secrets.token_hex(5);cfg=api('settings');q=[];worker=args.worker;root='tasks/'+worker
    assert api(root)['parent_task_id']=='master' and api(root)['name'].startswith('v3-accept-')
    def timeout(fn,seconds=110):
     until=time.monotonic()+seconds
     while time.monotonic()<until:
      val=fn()
      if val:return val
      time.sleep(.1)
     raise RuntimeError('timed out waiting for '+str(fn))
    def local(args):
     return subprocess.run([str(Path.cwd()/'bin/sbx'),*args],env={**os.environ,'SBOX_CONTROL_SOCKET':str(data/'tasks'/worker/'control.sock')},check=True,capture_output=True,text=True,timeout=10).stdout
    def query(q,*args):
     with sqlite3.connect(f'file:{data}/sbox.sqlite3?mode=ro',uri=True) as db:return db.execute(q,args).fetchall()
    def unit_time(at):return datetime.datetime.fromisoformat(at.replace('Z','+00:00'))
    try:
     api('settings',{'max_concurrent_tasks':1,'master_idle_timeout_sec':3},'PATCH')
     for i in range(3):
      t=api('tasks',{'name':'FIFO '+run+' '+str(i),'engine':'pi','nodes':[{'name':'worker','level':'L1'}],'model_id':args.model});q.append(t['id'])
      v=api('tasks/'+t['id']+'/prompt',{'text':'Use bash exactly once to run sbx exec worker -- sleep 5. Reply with exactly FIFO-'+run+'. End your turn without filing a completion report.'})
      if i:assert v=={'state':'QUEUED'}, v
     timeout(lambda:all(api('tasks/'+id)['state']=='IDLE' for id in q))
     stamps=[query("select seq,at from events where task=? and kind='user.prompt'",id) for id in q]
     assert all(len(s)==1 for s in stamps) and [s[0][0] for s in stamps]==sorted(s[0][0] for s in stamps)
     print('FIFO workers, prompt admissions and supplier tokens',[(id,s[0],api('tasks/'+id)['used_tokens']) for id,s in zip(q,stamps)],flush=True)
     cp=next(x['id'] for x in api(root+'/snapshots') if x['tag']=='Pi turn')
     api(root+'/snapshots/'+cp+'/restore',{})
     wakecount=lambda:query("select count(*) from events where task='master' and kind='user.prompt' and json_extract(data,'$.text') like '[SYSTEM WAKEUP]%'")[0][0]
     before=wakecount()
     local(['board','set','--phase','Review','--current',run,'--steps','[{"title":"Review","status":"active"}]'])
     time.sleep(1.8);assert wakecount()==before
     api(root+'/prompt',{'text':'Use bash only once to execute sbx exec worker -- sleep 6. After this returns reply briefly and end. The two completion reports for this check are being filed separately.'})
     for label in ['first','second']:
      local(['report','--status','success','--summary','Merged '+label+' '+run])
     timeout(lambda:wakecount()>before)
     rows=query("select at,data from events where task='master' and kind='user.prompt' and json_extract(data,'$.text') like ? order by seq desc limit 1",'%'+run+'%')
     assert rows
     body=json.loads(rows[0][1])['text']
     assert 'Merged first '+run in body and 'Merged second '+run in body
     received=query("select created_at from master_inbox where json_extract(payload,'$.summary')=?", 'Merged first '+run)[0][0]
     elapsed=(unit_time(rows[0][0])-unit_time(received)).total_seconds()
     assert elapsed>=1.45,elapsed
     timeout(lambda:api('tasks/master')['state']=='IDLE' and not (data/'tasks/master/control.sock').exists(),100)
     print('merged inbox rows 2; single wake; seconds from first report to durable master prompt',elapsed,'master process released and session retained',len(list((data/'tasks/master/agent-sessions').glob('*.jsonl'))),flush=True)
     assert wakecount()==before+1
     print('PASS physical FIFO, receipt accounting, silent board, combined wake and master idle release',flush=True)
    finally:
     api('settings',cfg,'PATCH')
     for id in q:
      if api('tasks/'+id)['state'] in ('QUEUED','RUNNING'):api('tasks/'+id+'/interrupt',{})
      api('tasks/'+id+'/release',{})
