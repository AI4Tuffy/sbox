#!/usr/bin/env python3
"""Run a real master and worker through Pi, the configured model proxy and an L2 node."""
import argparse
import hashlib
import json
import secrets
import time
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--port', type=int, default=8173)
    parser.add_argument('--data', type=Path, default=Path('/var/lib/sbox'))
    parser.add_argument('--model', required=True)
    args = parser.parse_args()
    token = (args.data / 'admin-token').read_text().strip()
    def api(path, body=None, *, method=None, headers=None, raw=False):
        if body is not None and not isinstance(body, bytes):
            body = json.dumps(body).encode()
        req = Request(f'http://127.0.0.1:{args.port}/api/v1/'+path, data=body, method=method,
                      headers={'Authorization':'Bearer '+token,'Content-Type':'application/json',**(headers or {})})
        try:
            with urlopen(req, timeout=120) as r:
                b = r.read()
                return b if raw else json.loads(b) if b else None
        except HTTPError as e:
            raise RuntimeError(f'{req.method if method else req.get_method()} {path} HTTP {e.code}: {e.read(512)!r}') from None
    profiles = api('models')
    assert all(m['upstream_model'] == args.model for m in profiles if m['enabled'])
    master = api('tasks/master')
    assert master['model_id'] == args.model and master['role'] == 'master' and master['nodes'] == []
    session_before = master['used_tokens']
    run = secrets.token_hex(6)
    name = 'v3-accept-'+run
    filename = 'input-'+run+'.txt'
    blob = ('SBOX input '+run+'\n').encode()
    boundary = secrets.token_hex(16)
    body = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="{filename}"\r\n\r\n'.encode()
            +blob+f'\r\n--{boundary}--\r\n'.encode())
    receipt = api('tasks/master/import',body,headers={'Content-Type':'multipart/form-data; boundary='+boundary})
    assert receipt['size_bytes']==len(blob)
    plan = (f'Use bash to run sbx task create --name {name} --nodes worker:L2 --network offline --model {args.model}. '
            f'Use its returned ID. Run sbx task import ID --from src/{filename}. Then use sbx task prompt ID --text '
            f'with this full brief: Use sbx board set to record phase Build, current Copy and three steps. '
            f'Use sbx exec worker -- cp /workspace/src/{filename} /workspace/out/result.txt. '
            'Use sbx save --kind report --name result.txt --path /workspace/out/result.txt. '
            'Use sbx report --status success --summary "Copy complete" --deliverables followed by the returned deliverable ID. '
            'Then end your turn. Master: end your own turn after dispatch. Upon SYSTEM WAKEUP inspect the report and reply once.')
    print('run',run,'master initial tokens',session_before,flush=True)
    api('tasks/master/prompt',{'text':plan})
    deadline=time.monotonic()+420
    cursor=0
    worker=None
    delivered=False
    previous=None
    while time.monotonic()<deadline:
        m=api('tasks/master')
        if worker is None:
            worker=next((t for t in api('tasks') if t['name']==name and t.get('parent_task_id')=='master'),None)
        if worker:
            worker=api('tasks/'+worker['id'])
        for ev in api('tasks/master/events?since_seq='+str(cursor)):
            cursor=ev['seq']
            if ev['kind']=='user.prompt' and ev['data']['text'].startswith('[SYSTEM WAKEUP]') and worker and worker['id'] in ev['data']['text']:
                delivered=True
        status=(m['state'],m['used_tokens'],worker and worker['id'],worker and worker['state'],worker and worker['used_tokens'],delivered)
        if status!=previous: print('master / worker / wake',status,flush=True);previous=status
        if m['state'] in ('FAILED','PAUSED') or worker and worker['state'] in ('FAILED','PAUSED'):
            raise RuntimeError('unexpected task state '+repr(status))
        if delivered and worker and m['state']=='IDLE' and worker['state']=='IDLE' and all(n['state']=='STOPPED' for n in worker['nodes']):
            break
        time.sleep(.4)
    else: raise TimeoutError('master report, wake and release did not finish')
    root='tasks/'+worker['id']+'/'
    board,reports,outputs=map(api,(root+'board',root+'reports',root+'deliverables'))
    assert len(board['steps'])>=3 and len(reports)==1 and reports[0]['status']=='success'
    d=next(d for d in outputs if d['deliverable_id'] in reports[0]['deliverable_ids'])
    did=root+'deliverables/'+d['deliverable_id']
    assert d['sha256']==hashlib.sha256(blob).hexdigest() and api(did+'?download=1',raw=True)==blob
    assert api(did+'?offset=1&limit=4',raw=True)==blob[1:5]
    assert worker['used_tokens']>0 and m['used_tokens']>session_before
    cursor=0
    usage=[]
    while True:
        page=api(root+'events?since_seq='+str(cursor))
        if not page: break
        for ev in page:
            cursor=ev['seq']
            data=ev['data']
            if ev['kind']=='agent.raw' and data.get('type')=='message_end':
                msg=data.get('message',{})
                if msg.get('role')=='assistant':
                    assert msg.get('model')==args.model and msg.get('stopReason')!='error'
                    usage.append({k:msg['usage'].get(k,0) for k in ('input','output','cacheRead','cacheWrite')})
    assert sum(sum(u.values()) for u in usage)==worker['used_tokens']
    print(json.dumps({'worker':worker['id'],'board':board,'reports':reports,'deliverables':outputs,'receipts':usage,'token_total':worker['used_tokens']},ensure_ascii=False),flush=True)
    print('PASS real master dispatch, import, guest result, worker report, wake, release and provider accounting',flush=True)

if __name__=='__main__':
    main()
