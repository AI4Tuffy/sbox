import { useEffect, useState } from 'react'
import { errorMessage, json, webSocket } from './api'
import type { Task, WireEvent } from './api'

export type Board = {phase:string;current:string;steps:{title:string;status:string}[]}
type Index = {seq:number;unread:number;boards:Record<string,Board>;kernel_profiles:string[];mesh_ips:string[]}
export function useWorkbench(ready:boolean,refresh:()=>Promise<void>,update:(t:Task)=>void,remove:(id:string)=>void) {
 const [data,setData]=useState<Index>({seq:0,unread:0,boards:{},kernel_profiles:[],mesh_ips:[]})
 const [error,setError]=useState('')
 useEffect(()=>{
  if(!ready)return
  let closed=false, retry=0, cursor=0, socket:WebSocket|undefined
  const ac=new AbortController()
  function connect(){
   socket=webSocket('/events/global?since_seq='+cursor)
   socket.onopen=()=>setError('')
   socket.onmessage=({data})=>{try{
    const events=JSON.parse(data) as WireEvent[]
    for(const ev of events){if(ev.seq<=cursor)continue;const d=ev.data
     if(ev.kind==='board.updated'&&d)setData(old=>({...old,boards:{...old.boards,[ev.task_id]:d as Board}}))
     else if(ev.kind==='master.unread'&&typeof d?.count==='number'){const unread=d.count;setData(old=>({...old,unread}))}
     else if(ev.kind==='task.deleted'&&typeof d?.id==='string')remove(d.id)
     else if(d&&typeof d.id==='string'&&Array.isArray(d.nodes))update(d as Task)
     cursor=ev.seq
    }
   }catch(e){setError(errorMessage(e));socket?.close()}}
   socket.onclose=()=>{if(!closed)retry=window.setTimeout(connect,1000)}
  }
  async function init(){try{const index=await json<Index>('/workbench',{signal:ac.signal});if(closed)return;cursor=index.seq;setData(index);await refresh();if(!closed)connect()}catch(e){if(!closed){setError(errorMessage(e));retry=window.setTimeout(init,3000)}}}
  void init();return ()=>{closed=true;ac.abort();clearTimeout(retry);socket?.close()}
 },[ready,refresh,update,remove])
 return {data,error}
}
