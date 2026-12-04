#!/usr/bin/env python3
"""Verify managed guest services and immutable results against a real L2 checkpoint."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import secrets
import subprocess
import time
from urllib.request import Request,urlopen

p=argparse.ArgumentParser(description=__doc__)
p.add_argument('--port',type=int,default=8173)
p.add_argument('--data',type=Path,default=Path('/var/lib/sbox'))
p.add_argument('--task',required=True,help='An idle qualification L2 worker with an existing checkpoint')
a=p.parse_args()
token=(a.data/'admin-token').read_text().strip()
base=f'http://127.0.0.1:{a.port}/api/v1/tasks/'+a.task
def api(path='',body=None,raw=False,content_type='application/json'):
    req=Request(base+path,data=body if body is None or isinstance(body,bytes) else json.dumps(body).encode(),headers={'Authorization':'Bearer '+token,'Content-Type':content_type})
    with urlopen(req,timeout=120) as r:
        b=r.read()
        return b if raw else json.loads(b) if b else None
task=api()
assert task['name'].startswith('v3-accept-') and task['state']=='IDLE' and [n['level'] for n in task['nodes']]==['L2']
env={**os.environ,'SBOX_CONTROL_SOCKET':str(a.data/'tasks'/a.task/'control.sock')}
cli=Path(__file__).resolve().parents[1]/'bin/sbx'
def sbx(*args,raw=False):
    result=subprocess.run([cli,*args],env=env,capture_output=True,timeout=30)
    if result.returncode: raise RuntimeError(f"sbx {args[0]} exit {result.returncode}: {result.stderr.decode()} {result.stdout.decode()}")
    return result.stdout if raw else json.loads(result.stdout)
node=task['nodes'][0]['name']
mark=secrets.token_hex(8)
svc='qualification-'+mark
try:
    original=next(s['id'] for s in api('/snapshots') if s['tag']=='Pi turn')
    api('/snapshots/'+original+'/restore',{})
    sbx('bg','start','--stage-bin',node,svc,'--','/bin/sh','-c','echo service-ready; exec sleep 1200')
    for _ in range(100):
        if 'service-ready' in sbx('bg','logs','--tail','8192',node,svc)['text']: break
        time.sleep(.02)
    else: raise RuntimeError('service did not produce its log')
    assert sbx('bg','list',node)[svc]=='running'
    api('/snapshots',{'tag':'service-'+mark})
    point=next(s for s in api('/snapshots') if s['tag']=='service-'+mark)
    filename='src/proof-'+mark
    boundary=secrets.token_hex(12)
    body=(f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="proof-{mark}"\r\n\r\n'+mark+f'\r\n--{boundary}--\r\n').encode()
    api('/import',body,content_type='multipart/form-data; boundary='+boundary)
    d=sbx('save','--kind','report','--name','proof','--path','/workspace/'+filename)
    assert d['sha256']==hashlib.sha256(mark.encode()).hexdigest()
    sbx('bg','stop',node,svc)
    assert svc not in (sbx('bg','list',node) or {})
    api('/snapshots/'+point['id']+'/restore',{})
    assert sbx('bg','list',node)[svc]=='running'
    assert 'service-ready' in sbx('bg','logs',node,svc)['text']
    assert filename.split('/')[1] not in [e['name'] for e in api('/files?path=src')]
    assert api('/deliverables/'+d['deliverable_id']+'?download=1',raw=True)==mark.encode()
    api('/interrupt',{})
    remaining=api()['nodes'][0]['state']
    if remaining!='STOPPED': assert svc not in (sbx('bg','list',node) or {})
    print(json.dumps({'task':a.task,'checkpoint':point['id'],'service':svc,'deliverable':d,'post_interrupt_node':remaining}))
    print('PASS staged background service, byte logs, L2 unmount, memory restore, immutable output, interrupt cleanup')
finally:
    api('/release',{})
