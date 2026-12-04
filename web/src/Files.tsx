import { useEffect, useState } from 'react'
import { bytes, errorMessage, json, request, taskPath } from './api'

type Deliverable = {deliverable_id:string;name:string;kind:string;summary:string;size_bytes:number;sha256:string}
type Report = {id:string;status:string;summary:string;deliverable_ids:string[]}
type Entry = {name:string;directory:boolean;size_bytes:number}
export function Files({task,version}:{task:string;version:number}) {
 const [path,setPath]=useState(''),[reload,setReload]=useState(0),[error,setError]=useState(''),[pending,setPending]=useState(false)
 const [files,setFiles]=useState<Entry[]>([]),[outputs,setOutputs]=useState<Deliverable[]>([]),[reports,setReports]=useState<Report[]>([])
 const [preview,setPreview]=useState<{name:string;text:string}>()
 useEffect(()=>{const ac=new AbortController()
 void Promise.all([json<Deliverable[]>(taskPath(task,'deliverables'),{signal:ac.signal}),json<Report[]>(taskPath(task,'reports'),{signal:ac.signal})]).then(([d,r])=>{setOutputs(d);setReports(r)},e=>{if(!ac.signal.aborted)setError(errorMessage(e))})
 return ()=>ac.abort()},[task,version])
 useEffect(()=>{const ac=new AbortController();setError('');setFiles([])
 void json<Entry[]>(taskPath(task,'files?path='+encodeURIComponent(path||'.')),{signal:ac.signal}).then(setFiles,e=>{if(!ac.signal.aborted)setError(errorMessage(e))})
 return ()=>ac.abort()},[task,path,reload])
 return <section className="files-view"><h2>Deliverables</h2>
 {outputs.length===0&&<p>No saved deliverables</p>}{outputs.map(d=>{const resource=taskPath(task,'deliverables/'+encodeURIComponent(d.deliverable_id));return <div className="file-row" key={d.deliverable_id}><div><strong>{d.name}</strong><small>{d.kind} · {bytes(d.size_bytes)} {d.summary}</small></div>
 {d.kind!=='binary'&&<button className="button" onClick={()=>void request(resource+'?offset=0&limit=65536').then(r=>r.text()).then(text=>setPreview({name:d.name,text}),e=>setError(errorMessage(e)))}>Preview</button>}
 <a className="button" href={'/api/v1'+resource+'?download=1'} download={d.name}>Download</a></div>})}
 {preview&&<div><button className="button" onClick={()=>setPreview(undefined)}>Close preview</button><pre aria-label={preview.name}>{preview.text}</pre></div>}
 <h2>Reports</h2>{reports.length===0&&<p>No reports</p>}{reports.map(r=><div className="file-row" key={r.id}><strong>{r.status}</strong><span>{r.summary}</span></div>)}
 <h2>Workspace</h2><div className="file-row"><code>/workspace/{path}</code>{path&&<button className="button" onClick={()=>setPath(path.split('/').slice(0,-1).join('/'))}>Up</button>}
 <label className="button file-upload">{pending?'Importing…':'Import into src'}<input type="file" aria-label="Import into src" disabled={pending} onChange={async e=>{const file=e.target.files?.[0];if(!file)return;e.target.value='';setPending(true);setError('');try{const form=new FormData();form.append('file',file);await request(taskPath(task,'import'),{method:'POST',body:form});setPath('src');setReload(n=>n+1)}catch(e){setError(errorMessage(e))}finally{setPending(false)}}}/></label></div>
 {files.map(f=><div className="file-row" key={f.name}>{f.directory?<button className="button" onClick={()=>setPath(path?path+'/'+f.name:f.name)}>{f.name}/</button>:<><span>{f.name}</span><small>{bytes(f.size_bytes)}</small></>}</div>)}
 {error&&<div role="alert" className="form-error">{error}</div>}</section>
}
