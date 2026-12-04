import { ChevronDown, ChevronRight, Command, Folder, LockKeyhole, Plus, Server, X } from 'lucide-react'
import { createContext, memo, useContext, useEffect, useRef, useState } from 'react'
import type { FormEvent, ReactNode } from 'react'
import { useStore } from 'zustand'
import { bytes, defaultTokenLimit, engines, levels, maxTokenLimit, maxUsdLimit, money, networks } from './api'
import type { Engine, Level, Network, Node, Task } from './api'
import type { Board } from './useWorkbench'
import { Models,thinkingLevels } from './Models'
import type { Feed } from './stream'

export const DollarBudgets = createContext(false)

export function Segments<T extends string>({ label, options, value, onChange, disabled = false }: {
  label: string
  options: readonly { value: T; label: string }[]
  value: T
  onChange: (value: T) => void
  disabled?: boolean
}) {
  const index = options.findIndex((option) => option.value === value)
  return <div className="segments" role="group" aria-label={label}>
    <span className="segment-indicator" style={{ width: `${100 / options.length}%`, transform: `translateX(${index * 100}%)` }} />
    {options.map((option) => <button key={option.value} type="button" disabled={disabled} aria-pressed={option.value === value} onClick={() => onChange(option.value)}>{option.label}</button>)}
  </div>
}

export function Status({ state }: { state: string }) {
  const style = /^(READY|RUNNING|ACTIVE|ONLINE)$/i.test(state) ? 'ok' : /^(FAILED|CRASHED|STOPPED|OFFLINE|UNAVAILABLE)$/i.test(state) ? 'danger' : /^(QUEUED|INTERRUPTING|PAUSED|PENDING|STARTING|PROVISIONING)$/i.test(state) ? 'warn' : 'muted'
  return <span className={`status-dot ${style} ${state === 'RUNNING' ? 'pulse' : ''}`} role="img" aria-label={state} title={state} />
}

const NodeRow = memo(function NodeRow({ item, ip, selected, feed, select }: { item: Node; ip?: string; selected: boolean; feed: Feed; select: (name: string) => void }) {
  const pss = useStore(feed, (state) => Object.hasOwn(state.telemetry.node_pss_bytes, item.name) ? state.telemetry.node_pss_bytes[item.name] : item.pss_bytes)
  return <button className={`tree-row node-row ${selected ? 'selected' : ''}`} onClick={() => select(item.name)} aria-pressed={selected}>
    <div><div className="tree-title">{item.name}</div><div className="tree-meta"><span className="level">{item.level}</span>{ip && <span>{ip}</span>}{item.source_read_only && <span title="Read-only /workspace/src" aria-label="Read-only source"><LockKeyhole size={11} /></span>}<span className="numeric">{bytes(pss)}</span></div></div><Status state={item.state} />
  </button>
})

export function Sidebar({ tasks, task, node, feed, onTask, onNode, onCreate, meshIPs, unread, boards, onDelete }: {
  meshIPs:string[]
  unread:number
  boards:Record<string,Board>
  onDelete:(item:Task)=>void
  tasks: readonly Task[]
  task?: Task
  node: string
  feed: Feed
  onTask: (id: string) => void
  onNode: (name: string) => void
  onCreate: () => void
}) {
  const [projects, setProjects] = useState(true)
  const [compute, setCompute] = useState(true)
  const spent = task?.spent_usd ?? 0
  const budget = task?.budget_usd ?? 0
  const tokens = (task?.used_tokens ?? 0) + (task?.estimated_tokens ?? 0)
  const tokenLimit = task?.token_limit ?? 0
  const percent = Math.max(tokenLimit ? 100 * tokens / tokenLimit : 0, budget ? 100 * spent / budget : 0)
  const ChevronProjects = projects ? ChevronDown : ChevronRight
  const ChevronCompute = compute ? ChevronDown : ChevronRight
  return <nav className="sidebar" aria-label="Projects and compute">
    {tasks.some(t=>t.id==='master')&&<button className="tree-row master-row" onClick={()=>onTask('master')} aria-pressed={task?.id==='master'}><strong>Master Session</strong>{unread>0&&<span aria-label="Unread worker updates">{unread}</span>}</button>}
    <div className="sidebar-scroll">
      <div className="section-label sidebar-heading"><button className="tree-heading" onClick={() => setProjects(!projects)} aria-expanded={projects}><Folder size={16} /> Projects <ChevronProjects size={13}/></button><button className="icon-button" onClick={onCreate} aria-label="New task" title="New task"><Plus size={15}/></button></div>
      <div className={`disclosure ${projects ? 'open' : ''}`} inert={!projects}>
        <div className="disclosure-inner">
          {tasks.filter(item=>item.id!=='master').map(item=>{const board=boards[item.id];return <div key={item.id} className="project-line">
          <button className={'tree-row project-row '+(task?.id===item.id?'selected':'')} onClick={()=>onTask(item.id)} aria-pressed={task?.id===item.id}><span className="project-name"><span className="tree-title">{item.name}</span>{board&&<><small title={board.current}>{board.phase}</small><progress aria-label={item.name+' progress'} max={Math.max(1,board.steps.length)} value={board.steps.filter(s=>s.status==='done').length}/></>}</span><Status state={item.state}/></button>
          <button className="icon-button" aria-label={'Delete '+item.name} onClick={()=>onDelete(item)}><X size={13}/></button></div>})}
        </div>
      </div>
      <div className="section-label sidebar-heading compute-label">Compute</div>
      <button className="tree-heading" onClick={() => setCompute(!compute)} aria-expanded={compute}><Server size={16} /> <span>Sandboxes</span><ChevronCompute size={13} /></button>
      <div className={`disclosure ${compute ? 'open' : ''}`} inert={!compute}>
        <div className="disclosure-inner">
          {task ? <>
            <div className="tree-row agent-row"><div><div className="tree-title">{task.engine === 'pi' ? 'Agent Pi RPC' : 'Agent Claude'}</div><div className="tree-meta">{task.state}</div></div><Status state={task.state} /></div>
            {task.nodes.map((item,i) => <NodeRow ip={task.network==='lab-mesh'?meshIPs[i]:undefined} key={item.name} item={item} selected={node === item.name} feed={feed} select={onNode} />)}
          </> : <div className="tree-empty">No compute nodes</div>}
        </div>
      </div>
    </div>
    <div className="side-budget">
      <div className="meter-caption"><span>{tokenLimit ? 'Tokens' : 'Budget'}</span><span className="numeric budget-counter">{tokenLimit ? <><strong>{tokens.toLocaleString()}</strong> / {tokenLimit.toLocaleString()}</> : budget ? <><strong>{money(spent)}</strong> / {money(budget)}</> : '—'}</span></div>
      <Meter percent={task ? percent : null} tone={percent >= 100 ? 'danger' : undefined} label={tokenLimit ? "Token quota" : "Budget"} />
      {!!task?.estimated_tokens && <div className="tree-meta numeric">{(task.used_tokens ?? 0).toLocaleString()} confirmed · {task.estimated_tokens.toLocaleString()} estimated</div>}
      {task?.state === 'PAUSED' && task.blocked_reservation && <div className="tree-meta numeric">Request needs {task.blocked_reservation.tokens.toLocaleString()} tokens{(task.blocked_reservation.usd ?? 0) > 0 && budget > 0 ? ` · ${money(task.blocked_reservation.usd!)}` : ''}</div>}
      {task && <div className="tree-meta numeric">{(task.reserved_tokens ?? 0).toLocaleString()} reserved</div>}
      {!!tokenLimit && (spent > 0 || budget > 0) && <div className="tree-meta">Cost {money(spent)}{budget > 0 ? ` / ${money(budget)}` : ""}</div>}
    </div>
  </nav>
}

function Meter({ percent, tone, label }: { percent: number | null; tone?: string; label: string }) {
  const value = percent === null ? null : Math.max(0, Math.min(100, percent))
  return <div className={`meter ${tone ?? ''}`} role={value === null ? 'img' : 'meter'} aria-label={value === null ? `${label} unavailable` : label} aria-valuemin={value === null ? undefined : 0} aria-valuemax={value === null ? undefined : 100} aria-valuenow={value ?? undefined}>
    <div className="meter-fill" style={{ transform: `scaleX(${(value ?? 0) / 100})` }} />
  </div>
}

function Resources({ feed }: { feed: Feed }) {
  const telemetry = useStore(feed, (state) => state.telemetry)
  const { cpu_percent: cpu, ram_bytes: ram, ram_limit: ramLimit, quota_bytes: quota, quota_limit: quotaLimit } = telemetry
  return <>
    <h2 className="section-label">Resources</h2>
    <div className="resource-meter"><div className="meter-caption"><span>CPU</span><span className="numeric">{cpu == null ? '—' : `${cpu.toFixed(0)}%`}</span></div><Meter percent={cpu} label="CPU" /></div>
    <div className="resource-meter"><div className="meter-caption"><span>RAM</span><span className="numeric">{valueWithLimit(ram, ramLimit)}</span></div><Meter percent={ram != null && ramLimit ? 100 * ram / ramLimit : null} label="RAM" /></div>
    <div className="resource-meter"><div className="meter-caption"><span>XFS Quota</span><span className="numeric">{valueWithLimit(quota, quotaLimit)}</span></div><Meter percent={quota != null && quotaLimit ? 100 * quota / quotaLimit : null} label="XFS quota" /></div>
  </>
}

function valueWithLimit(value: number | null, limit: number | null) {
  return value == null && limit == null ? '—' : `${bytes(value)} / ${bytes(limit)}`
}

const networkOptions = networks.map((value) => ({ value, label: value }))
const engineOptions = engines.map((value) => ({ value, label: value === 'pi' ? 'Pi' : 'Claude' }))
const builtIns = [
  { name: 'Build', text: 'Build the project on the selected compute node and report any failing targets.' },
  { name: 'Test', text: 'Run the project’s tests on the selected compute node. Summarize any failures and point to the relevant logs.' },
  { name: 'Diagnose', text: 'Inspect the selected node’s recent failures and report the causes you can verify.' },
]

type Template = { name: string; text: string }
function savedTemplates(): Template[] {
  const saved = localStorage.getItem('sbox.prompt-templates')
  if (!saved) return builtIns
  try {
    const data: unknown = JSON.parse(saved)
    if (Array.isArray(data) && data.every((item) => item && typeof item.name === 'string' && typeof item.text === 'string')) return data
  } catch (error) {
    console.warn('Unable to read prompt templates', error)
  }
  return builtIns
}

export function Inspector({ task, feed, pending, onConfig, onTemplate }: {
  task?: Task
  feed: Feed
  pending: boolean
  onConfig: (config: { network?: Network; engine?: Engine; budget_usd?: number; token_limit?: number }) => void
  onTemplate: (text: string) => void
}) {
  const usdBudgets = useContext(DollarBudgets)
  const [templates, setTemplates] = useState(savedTemplates)
  const [managing, setManaging] = useState(false)
  const [templateName, nameTemplate] = useState('')
  const [templateText, textTemplate] = useState('')
  const save = (next: Template[]) => {
    setTemplates(next)
    localStorage.setItem('sbox.prompt-templates', JSON.stringify(next))
  }
  const edit = (template: Template) => {
    nameTemplate(template.name)
    textTemplate(template.text)
  }
  const submitTemplate = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    const name = templateName.trim()
    const text = templateText.trim()
    if (!name || !text) return
    save([...templates.filter((template) => template.name !== name), { name, text }])
    nameTemplate('')
    textTemplate('')
  }
  return <aside className="inspector" aria-label="Resources and configuration">
    <section className="inspector-section"><Resources feed={feed} /></section>
    <section className="inspector-section"><h2 className="section-label">Network policy</h2><Segments label="Network policy" options={networkOptions} value={task?.network ?? 'offline'} disabled={!task || pending} onChange={(network) => onConfig({ network })} /></section>
    <section className="inspector-section"><h2 className="section-label">Engine</h2><Segments label="Engine" options={engineOptions} value={task?.engine ?? 'pi'} disabled={!task || pending} onChange={(engine) => onConfig({ engine })} /></section>
    <section className="inspector-section"><h2 className="section-label">Token limit</h2>
      <form className="budget-editor" onSubmit={(event) => {
        event.preventDefault()
        const value = Number(new FormData(event.currentTarget).get("token_limit"))
        onConfig({ token_limit: value })
      }}>
        <input className="numeric" key={`${task?.id}:${task?.token_limit}`} name="token_limit" aria-label="Task token limit" type="number" step="1" min="1" max={maxTokenLimit} defaultValue={task?.token_limit} disabled={!task || pending} required />
        <button className="button" aria-label="Apply tokens" disabled={!task || pending}>Apply</button>
      </form>
      {usdBudgets ? <><h2 className="section-label">Optional USD limit</h2>
      <form className="budget-editor" onSubmit={(event) => {
        event.preventDefault()
        const value = Number(new FormData(event.currentTarget).get('budget'))
        if (Number.isFinite(value) && value >= 0) onConfig({ budget_usd: value })
      }}>
        <label className="dollar-field"><span>$</span><input key={`${task?.id ?? ''}:${task?.budget_usd ?? ''}`} name="budget" className="numeric" aria-label="Budget limit in USD" type="number" min="0" max={maxUsdLimit} step="0.01" placeholder="None" defaultValue={task?.budget_usd?.toFixed(2)} disabled={!task || pending} /></label>
        <button className="button" disabled={!task || pending}>Apply</button>
      </form></> : (task?.budget_usd ?? 0) > 0 && <button className="button" disabled={pending} onClick={() => onConfig({ budget_usd: 0 })}>Remove USD limit</button>}
    </section>
    <section className="inspector-section">
      <div className="section-heading"><h2 className="section-label">Templates</h2><button className="icon-button" title="Manage templates" aria-label="Manage templates" aria-expanded={managing} onClick={() => setManaging(!managing)}><Plus size={15} /></button></div>
      <div className="template-list">{templates.map((template) => <button className="chip" key={template.name} disabled={!task} onClick={() => onTemplate(template.text)}>{template.name}</button>)}</div>
      <div className={`disclosure ${managing ? 'open' : ''}`} inert={!managing}><div className="disclosure-inner">
        <form className="template-form" onSubmit={submitTemplate}>
          <input value={templateName} onChange={(event) => nameTemplate(event.target.value)} aria-label="Template name" placeholder="Name" maxLength={32} required />
          <textarea value={templateText} onChange={(event) => textTemplate(event.target.value)} aria-label="Template prompt" placeholder="Prompt" rows={3} maxLength={4000} required />
          <button className="button" type="submit">Save template</button>
        </form>
        {templates.map((template) => <div className="template-controls" key={template.name}><button className="text-button" onClick={() => edit(template)}>{template.name}</button><button className="icon-button" aria-label={`Remove ${template.name} template`} onClick={() => save(templates.filter((item) => item !== template))}><X size={13} /></button></div>)}
      </div></div>
    </section>
  </aside>
}

export function Modal({ title, children, onClose, error }: { title: string; children: ReactNode; onClose: () => void; error?: string }) {
  const dialog = useRef<HTMLDialogElement>(null)
  useEffect(() => {
    const element = dialog.current!
    element.showModal()
    return () => element.close()
  }, [])
  return <dialog className="dialog" ref={dialog} aria-label={title} onCancel={(event) => { event.preventDefault(); onClose() }} onClick={(event) => {
    if (event.target === event.currentTarget) {
      const rect = event.currentTarget.getBoundingClientRect()
      if (event.clientX < rect.left || event.clientX > rect.right || event.clientY < rect.top || event.clientY > rect.bottom) onClose()
    }
  }}>
    <div className="dialog-heading"><h2>{title}</h2><button className="icon-button" aria-label="Close dialog" onClick={onClose}><X size={17} /></button></div>
    {children}
    {error && <p className="dialog-error form-error" role="alert">{error}</p>}
  </dialog>
}

export type CreateTask = { model_id?:string;thinking_level?:string;name: string; nodes: { name: string; level: Level; kernel_profile?: string;source_read_only: boolean }[]; engine: Engine; network: Network; token_limit: number; budget_usd?: number }
export function NewTaskForm({ pending, onCreate,kernelProfiles }: {kernelProfiles:readonly string[]; pending: boolean; onCreate: (options: CreateTask) => void }) {
  const usdBudgets = useContext(DollarBudgets)
  const profiles=useContext(Models).filter(p=>p.enabled)
  const [modelID,setModelID]=useState(profiles.find(p=>p.is_worker_default)?.id??'')
  const model=profiles.find(p=>p.id===modelID)
  const [nodes, setNodes] = useState([{ key: 0, name: 'worker-a', level: 'L2' as Level, readOnly: false }])
  const nodeKey = useRef(1)
  const [warning, setWarning] = useState('')
  return <form className="dialog-form" onSubmit={(event) => {
    event.preventDefault()
    const fields = new FormData(event.currentTarget)
    const requested = nodes.map(({ key,name, level, readOnly }) => ({ name: name.trim(), level, source_read_only: readOnly,...(level==='L3'&&fields.get('kernel-'+key)?{kernel_profile:String(fields.get('kernel-'+key))}:{}) }))
    if (new Set(requested.map(({ name }) => name)).size !== requested.length) {
      setWarning('Use a unique name for each node.')
      return
    }
    setWarning('')
    onCreate({model_id:modelID,thinking_level:String(fields.get("thinking_level")??""), name: String(fields.get('name')).trim(), nodes: requested, engine: fields.get('engine') as Engine, network: fields.get('network') as Network, token_limit: Number(fields.get('token_limit')), ...(fields.get('budget') ? { budget_usd: Number(fields.get('budget')) } : {}) })
  }}>
    <label>Task name<input name="name" required maxLength={120} placeholder="Example: build-check" autoFocus pattern=".*\S.*" /></label>
    <div className="form-columns"><label>Engine<select name="engine">{engineOptions.map(({ value, label }) => <option key={value} value={value}>{label}</option>)}</select></label><label>Network policy<select name="network">{networks.map((item) => <option key={item}>{item}</option>)}</select></label></div>
    <div className="form-columns"><label>Model<select aria-label="New task model" value={modelID} onChange={e=>setModelID(e.target.value)}><option value="">Worker default</option>{profiles.map(p=><option key={p.id} value={p.id}>{p.name}</option>)}</select></label>{model?.supports_thinking&&<label>Thinking level<select key={model.id} name="thinking_level" defaultValue={model.default_thinking}>{thinkingLevels.map(l=><option key={l}>{l}</option>)}</select></label>}</div>
    <label>Token limit<input className="numeric" type="number" name="token_limit" min="1" max={maxTokenLimit} step="1" required defaultValue={defaultTokenLimit} /></label>
    {usdBudgets && <label>Budget limit (USD)<input className="numeric" type="number" name="budget" min="0.01" max={maxUsdLimit} step="0.01" placeholder="Optional" /></label>}
    <div className="section-heading"><span>Compute nodes</span><button type="button" className="button" onClick={() => {
      const key = nodeKey.current++
      setNodes([...nodes, { key, name: `worker-${key + 1}`, level: 'L2', readOnly: false }])
    }}><Plus size={14} /> Add node</button></div>
    {nodes.map((item, index) => <div key={item.key} className="node-fields">
      <input aria-label={`Node ${index + 1} name`} value={item.name} onChange={(event) => setNodes(nodes.map((node) => node.key === item.key ? { ...node, name: event.target.value } : node))} maxLength={64} pattern="[A-Za-z0-9][A-Za-z0-9_\-]*" required />
      <select aria-label={`Node ${index + 1} level`} value={item.level} onChange={(event) => setNodes(nodes.map((node) => node.key === item.key ? { ...node, level: event.target.value as Level } : node))}>{levels.map((item) => <option key={item}>{item}</option>)}</select>
      <button type="button" className="icon-button" aria-label={`Remove node ${index + 1}`} disabled={nodes.length === 1} onClick={() => setNodes(nodes.filter((node) => node.key !== item.key))}><X size={16} /></button>
      {item.level==='L3'&&<label>Kernel profile<select name={'kernel-'+item.key}><option value="">Host default</option>{kernelProfiles.map(k=><option key={k}>{k}</option>)}</select></label>}
      <label className="node-readonly"><input type="checkbox" aria-label={`Read-only source for node ${index + 1}`} checked={item.readOnly} onChange={(event) => setNodes(nodes.map((node) => node.key === item.key ? { ...node, readOnly: event.target.checked } : node))} />Read-only source</label>
    </div>)}
    {warning && <div role="alert" className="form-error">{warning}</div>}
    <div className="dialog-actions"><button className="button primary" disabled={pending}>{pending ? 'Creating…' : 'Create task'}</button></div>
  </form>
}

export function Shortcut({ children }: { children: ReactNode }) {
  return <kbd className="shortcut">{children}</kbd>
}

export function AppCommands({ commands }: { commands: { name: string; key?: string; run: () => void; disabled?: boolean }[] }) {
  const [search, setSearch] = useState('')
  const list = commands.filter(({ name }) => name.toLowerCase().includes(search.trim().toLowerCase()))
  const results = useRef<HTMLDivElement>(null)
  return <div className="command-palette">
    <label className="command-search"><Command size={16} /><input autoFocus placeholder="Search commands" aria-label="Search commands" value={search} onChange={(event) => setSearch(event.target.value)} onKeyDown={(event) => {
      if (event.key === 'ArrowDown') { event.preventDefault(); results.current?.querySelector<HTMLButtonElement>('button:not(:disabled)')?.focus() }
      if (event.key === 'Enter') list.find(({ disabled }) => !disabled)?.run()
    }} /></label>
    <div className="command-results" ref={results}>{list.map(({ name, key, run, disabled }) => <button key={name} disabled={disabled} onClick={run} onKeyDown={(event) => {
      if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return
      event.preventDefault()
      const options = [...(results.current?.querySelectorAll<HTMLButtonElement>('button:not(:disabled)') ?? [])]
      const selected = options.indexOf(event.currentTarget)
      options[selected + (event.key === 'ArrowUp' ? -1 : 1)]?.focus()
    }}>{name}{key && <Shortcut>{key}</Shortcut>}</button>)}{!list.length && <div className="tree-empty">No matching commands</div>}</div>
  </div>
}
