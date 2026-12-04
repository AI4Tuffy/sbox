import { createContext, useEffect, useState } from 'react'
import { errorMessage, json, request, write } from './api'

export const thinkingLevels = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh']
const protocols = ['anthropic-messages', 'openai-completions', 'openai-responses']
const prices = ['input_nusd','output_nusd','cached_nusd','cache_write_nusd'] as const
const switches = ['enabled','supports_vision','supports_thinking','is_master_default','is_worker_default'] as const
export type Model = {
 id: string; name: string; api_type: string; upstream_model: string; base_url: string; context_window: number; max_output: number
 updated_at: string; default_thinking: string; key_hint: string; has_key: boolean
} & Record<typeof prices[number],number> & Record<typeof switches[number],boolean>
export const Models = createContext<readonly Model[]>([])
type Settings = {max_concurrent_tasks:number;master_idle_timeout_sec:number;auto_release_on_report:boolean}
export function ModelSettings({models, refresh}:{models:readonly Model[];refresh:()=>Promise<void>}) {
 const [id,select]=useState(models[0]?.id ?? '')
 const profile=models.find(p=>p.id===id)
 const [settings,setSettings]=useState<Settings>()
 const [message,notify]=useState(''), [error,setError]=useState(''),[busy,setBusy]=useState(false)
 useEffect(()=>{const ac=new AbortController();void json<Settings>('/settings',{signal:ac.signal}).then(setSettings,e=>{if(!ac.signal.aborted)setError(errorMessage(e))});return ()=>ac.abort()},[])
 async function act(fn:()=>Promise<string>){setBusy(true);setError('');notify('');try{notify(await fn())}catch(e){setError(errorMessage(e))}finally{setBusy(false)}}
 return <div className="model-settings"><label>Profile<select value={id} onChange={e=>{select(e.target.value);notify('');setError('')}}><option value="">New profile</option>{models.map(p=><option key={p.id} value={p.id}>{p.name}</option>)}</select></label>
 <form className="dialog-form" key={profile?.id??''} onSubmit={e=>{e.preventDefault();const fields=new FormData(e.currentTarget);const form=e.currentTarget
 void act(async()=>{const body:Record<string,unknown>={};for(const key of ['id','name','api_type','base_url','upstream_model','default_thinking'])body[key]=fields.get(key)
 for(const key of ['context_window','max_output',...prices])body[key]=fields.get(key)===''?-1:Number(fields.get(key))
 for(const key of switches)body[key]=fields.has(key)
 if(!body.supports_thinking)body.default_thinking='off'
 if(profile)body.updated_at=profile.updated_at
 if(fields.get('api_key'))body.api_key=fields.get('api_key')
 await write(profile?'/models/'+encodeURIComponent(profile.id):'/models',body,profile?'PATCH':'POST')
 ;(form.elements.namedItem('api_key') as HTMLInputElement).value=''
 await refresh();select(String(body.id));return 'Model saved'})}}>
 <div className="form-columns"><label>Profile ID<input name="id" defaultValue={profile?.id} readOnly={!!profile} required/></label><label>Name<input name="name" defaultValue={profile?.name} required/></label></div>
 <label>API type<select name="api_type" defaultValue={profile?.api_type??'openai-completions'}>{protocols.map(api=><option key={api}>{api}</option>)}</select></label>
 <label>Base URL<input name="base_url" type="url" defaultValue={profile?.base_url} required/></label>
 <div className="form-columns"><label>Upstream model<input name="upstream_model" defaultValue={profile?.upstream_model} required/></label><label>API key<input name="api_key" type="password" autoComplete="new-password" placeholder={profile?.has_key?'Leave blank to keep current key':'Provider key'}/></label></div>
 <div className="form-columns">{(['context_window','max_output'] as const).map((key,i)=><label key={key}>{['Context window','Max output'][i]}<input type="number" min="1" step="1" name={key} defaultValue={profile?.[key]} required/></label>)}</div>
 <div className="model-checks">{switches.map((key,i)=><label key={key}><input name={key} type="checkbox" defaultChecked={profile?.[key]??key==='enabled'}/>{['Enabled','Vision','Thinking','Master default','Worker default'][i]}</label>)}</div>
 <label>Default thinking<select name="default_thinking" defaultValue={profile?.default_thinking??'off'}>{thinkingLevels.map(t=><option key={t}>{t}</option>)}</select></label>
 <details><summary>Rates (nUSD per token)</summary><div className="form-columns">{prices.map((key,i)=><label key={key}>{['Input','Output','Cached input','Cache write'][i]}<input type="number" min="0" step="1" name={key} defaultValue={profile&&profile[key]>=0?profile[key]:''} placeholder="Unpriced"/></label>)}</div></details>
 <div className="dialog-actions">{profile&&<><button className="button danger" type="button" disabled={busy} onClick={()=>{if(window.confirm('Delete model '+profile.name+'?'))void act(async()=>{await request('/models/'+encodeURIComponent(profile.id),{method:'DELETE'});await refresh();select('');return 'Model deleted'})}}>Delete model</button><button className="button" type="button" disabled={busy} onClick={()=>void act(async()=>{const receipt=await (await write('/models/'+encodeURIComponent(profile.id)+'/test')).json();return 'Connected · '+receipt.latency_ms+' ms'})}>Test connection</button></>}<button className="button primary" disabled={busy}>Save model</button></div></form>
 {settings&&<form className="dialog-form" onSubmit={e=>{e.preventDefault();const f=new FormData(e.currentTarget);void act(async()=>{setSettings(await (await write('/settings',{max_concurrent_tasks:Number(f.get('max')),master_idle_timeout_sec:Number(f.get('idle')),auto_release_on_report:f.has('release')},'PATCH')).json());return 'Settings saved'})}}>
 <h3>Scheduling</h3><div className="form-columns"><label>Concurrent workers<input name="max" type="number" min="1" max="256" defaultValue={settings.max_concurrent_tasks} required/></label><label>Master idle timeout (s)<input name="idle" type="number" min="1" max="86400" defaultValue={settings.master_idle_timeout_sec} required/></label></div>
 <label className="model-check"><input type="checkbox" name="release" defaultChecked={settings.auto_release_on_report}/>Release workers after report</label><button className="button" disabled={busy}>Save settings</button></form>}
 {error&&<p role="alert">{error}</p>}{message&&<p role="status">{message}</p>}</div>
}
