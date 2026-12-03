import { ArrowUp, Box, ChevronRight, Command, Copy, LogOut, PanelLeft, PanelRight, Plus, RotateCcw, Square } from 'lucide-react'
import { lazy, memo, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { useStore } from 'zustand'
import { ApiError, clock, errorMessage, json, taskPath, write } from './api'
import type { Snapshot, Task } from './api'
import { AppCommands, Inspector, Modal, NewTaskForm, Segments, Shortcut, Sidebar } from './Controls'
import type { CreateTask } from './Controls'
import { Session } from './Session'
import { connectFeed, createFeed } from './stream'
import type { Branch, Feed } from './stream'

const Terminal = lazy(() => import('./Terminal').then(({ Terminal }) => ({ default: Terminal })))
const views = ['Session', 'Terminal', 'Timeline'] as const
type View = (typeof views)[number]
const composeModes = [{ value: 'steer', label: 'Steer' }, { value: 'follow-up', label: 'Follow-up' }] as const
type ComposeMode = (typeof composeModes)[number]['value']
type Dialog = 'create' | 'snapshot' | 'restore' | 'commands' | null

export default function App() {
  const [tasks, setTasks] = useState<Task[]>([])
  const [selection, setSelection] = useState<string>()
  const [status, setStatus] = useState<'loading' | 'login' | 'ready' | 'error'>('loading')
  const [loginError, setLoginError] = useState('')
  const [loginPending, setLoginPending] = useState(false)
  const requests = useRef(0)
  const requireLogin = useCallback(() => { setStatus('login') }, [])
  const refresh = useCallback(async () => {
    const sequence = ++requests.current
    try {
      const list = await json<Task[]>('/tasks')
      if (sequence !== requests.current) return
      setTasks(list)
      setSelection((selected) => list.some(({ id }) => id === selected) ? selected : list[0]?.id)
      setStatus('ready')
    } catch (error) {
      if (sequence !== requests.current) return
      if (error instanceof ApiError && error.status === 401) setStatus('login')
      else { setLoginError(errorMessage(error)); setStatus('error') }
    }
  }, [])
  useEffect(() => { void refresh() }, [refresh])
  const authenticate = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (loginPending) return
    const token = new FormData(event.currentTarget).get('token')
    setLoginPending(true)
    setLoginError('')
    try {
      await write('/login', { token })
      await refresh()
    } catch (error) {
      setLoginError(errorMessage(error))
    } finally {
      setLoginPending(false)
    }
  }
  const updateTask = useCallback((task: Task) => {
    setTasks((previous) => previous.some(({ id }) => id === task.id) ? previous.map((current) => current.id === task.id ? task : current) : [...previous, task])
  }, [])
  const create = useCallback(async (config: CreateTask) => {
    const response = await write('/tasks', config)
    const task = await response.json() as Task
    updateTask(task)
    setSelection(task.id)
  }, [updateTask])
  const task = tasks.find(({ id }) => id === selection)
  if (status !== 'ready') return <div className="app-shell">
    <header className="app-header"><Brand /></header>
    <div className="launch-view">
      {status === 'login' ? <form className="login" onSubmit={(event) => void authenticate(event)}>
        <h1>Connect to SBOX</h1><label>Access token<input name="token" type="password" autoComplete="current-password" spellCheck={false} required autoFocus /></label>
        {loginError && <div className="form-error" role="alert">{loginError}</div>}
        <button className="button primary" disabled={loginPending}>{loginPending ? 'Connecting…' : 'Connect'}</button>
      </form> : status === 'error' ? <div className="empty-state"><h2>Unable to connect</h2><p role="alert">{loginError}</p><button className="button" onClick={() => void refresh()}>Retry</button></div> : <span role="status" className="loading">Connecting…</span>}
    </div>
  </div>
  return <Workbench task={task} tasks={tasks} select={setSelection} onCreate={create} onUpdate={updateTask} onLogin={requireLogin} />
}

function Brand() {
  return <div className="brand"><span className="brand-icon" aria-hidden="true" /> SBOX</div>
}

function Workbench({ task, tasks, select, onCreate, onUpdate, onLogin }: {
  task?: Task
  tasks: readonly Task[]
  select: (id: string) => void
  onCreate: (task: CreateTask) => Promise<void>
  onUpdate: (task: Task) => void
  onLogin: () => void
}) {
  const [view, setView] = useState<View>('Session')
  const [dialog, setDialog] = useState<Dialog>(null)
  const [left, setLeft] = useState(() => window.innerWidth >= 760)
  const [right, setRight] = useState(() => window.innerWidth >= 1040)
  const [notice, setNotice] = useState<{ text: string; error?: boolean } | null>(null)
  const [pendingCreate, setPendingCreate] = useState(false)
  const feed = useMemo(createFeed, [task?.id])
  const settings = useRef<{ interrupt?: () => void; send?: () => void }>({})
  const [nodeSelection, setNodeSelection] = useState<{ task?: string; node?: string }>({})
  const node = task?.nodes.find((item) => item.name === nodeSelection.node && task.id === nodeSelection.task)?.name ?? task?.nodes[0]?.name ?? ''
  const selectNode = useCallback((name: string) => setNodeSelection({ task: task?.id, node: name }), [task?.id])
  const close = useCallback(() => setDialog(null), [])
  const notify = useCallback((text: string, error?: boolean) => setNotice({ text, error }), [])
  const report = useCallback((error: unknown) => {
    if (error instanceof ApiError && error.status === 401) onLogin()
    else notify(errorMessage(error), true)
  }, [notify, onLogin])
  const open = (next: Dialog) => { setNotice(null); setDialog(next) }
  useEffect(() => {
    if (!notice || notice.error) return
    const timeout = window.setTimeout(() => setNotice(null), 3600)
    return () => clearTimeout(timeout)
  }, [notice])
  useEffect(() => {
    const keys = (event: KeyboardEvent) => {
      const mod = event.metaKey || event.ctrlKey
      const key = event.key.toLowerCase()
      if (mod && key === 'k') { event.preventDefault(); setDialog((current) => current === 'commands' ? null : 'commands'); return }
      if (dialog) return
      if (mod && key === 'b') { event.preventDefault(); setLeft((current) => !current); return }
      if (mod && event.key === 'Enter') { event.preventDefault(); settings.current.send?.(); return }
      if (event.altKey && ['Digit1', 'Digit2', 'Digit3'].includes(event.code)) {
        const next = views[Number(event.code.at(-1)) - 1]
        if (next) { event.preventDefault(); setView(next) }
        return
      }
      if (event.key === 'Escape' && task) { event.preventDefault(); event.stopPropagation(); settings.current.interrupt?.() }
    }
    document.addEventListener('keydown', keys, true)
    return () => document.removeEventListener('keydown', keys, true)
  }, [dialog, task])
  const inspect = () => setRight((previous) => !previous)
  const newTask = () => open('create')
  const changeTask = (id: string) => { select(id); setView('Session'); close(); setNotice(null) }
  return <div className="app-shell">
    <header className="app-header">
      <Brand />
      <div className="breadcrumb"><span>Sandbox</span><ChevronRight size={13} /><strong>{task?.name ?? 'Workbench'}</strong></div>
      <div className="header-actions">
        <button className="icon-button" onClick={() => setLeft(!left)} aria-label="Toggle projects" title="Toggle projects (Ctrl+B)" aria-pressed={left}><PanelLeft size={17} /></button>
        <button className="icon-button" onClick={() => open('commands')} aria-label="Command palette" title="Command palette (Ctrl+K)"><Command size={17} /></button>
        <button className="icon-button" onClick={inspect} aria-label="Toggle configuration" title="Toggle configuration" aria-pressed={right}><PanelRight size={17} /></button>
        <button className="icon-button" onClick={() => { void write('/logout').then(onLogin, report) }} aria-label="Sign out" title="Sign out"><LogOut size={17} /></button>
      </div>
    </header>
    <div className={`workbench ${left ? 'left-open' : ''} ${right ? 'right-open' : ''}`}>
      <div className="left-drawer" inert={!left}><Sidebar tasks={tasks} task={task} node={node} feed={feed} onTask={changeTask} onNode={selectNode} onCreate={newTask} /></div>
      <main className="center">
        <div className="center-toolbar">
          <div className="view-tabs" role="tablist" aria-label="Workbench view" onKeyDown={(event) => {
            if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return
            event.preventDefault()
            const index = views.indexOf(view)
            const next = event.key === 'Home' ? 0 : event.key === 'End' ? views.length - 1 : (index + (event.key === 'ArrowLeft' ? -1 : 1) + views.length) % views.length
            const selected = views[next]!
            setView(selected)
            document.getElementById(`tab-${selected}`)?.focus()
          }}>
            <div className="tab-indicator" style={{ transform: `translateX(${views.indexOf(view) * 100}%)` }} />
            {views.map((item) => <button id={`tab-${item}`} key={item} role="tab" aria-selected={view === item} aria-controls={`view-${item}`} tabIndex={view === item ? 0 : -1} onClick={() => setView(item)}>{item}</button>)}
          </div>
          <div className="snapshot-actions">
            <button className="button" disabled={!task} onClick={() => open('snapshot')}><Copy size={14} /> <span>Snapshot</span></button>
            <button className="button" disabled={!task} onClick={() => open('restore')}><RotateCcw size={14} /> <span>Restore</span></button>
          </div>
        </div>
        {task ? <TaskView key={task.id} task={task} view={view} dialog={dialog} close={close} node={node} selectNode={selectNode} onUpdate={onUpdate} onLogin={onLogin} notify={notify} report={report} settings={settings} feed={feed} right={right} error={notice?.error ? notice.text : undefined} /> :
          <div className="view-area"><div className="empty-state"><Box size={29} /><h1>Create a task</h1><button className="button primary" onClick={newTask}><Plus size={15} /> New task</button></div></div>}
      </main>
    </div>
    {!task && <div className={`right-drawer empty-inspector ${right ? 'open' : ''}`} inert={!right}><Inspector feed={feed} pending={false} onConfig={() => {}} onTemplate={() => {}} /></div>}
    {notice && !(dialog && notice.error) && <div className={`toast ${notice.error ? 'toast-error' : ''}`} role={notice.error ? 'alert' : 'status'}><span>{notice.text}</span><button className="icon-button" onClick={() => setNotice(null)} aria-label="Dismiss notification">×</button></div>}
    {dialog === 'create' && <Modal title="New task" onClose={close} error={notice?.error ? notice.text : undefined}><NewTaskForm pending={pendingCreate} onCreate={(options) => {
      if (pendingCreate) return
      setPendingCreate(true)
      void onCreate(options).then(() => { setView('Session'); close() }, report).finally(() => setPendingCreate(false))
    }} /></Modal>}
    {dialog === 'commands' && <Modal title="Commands" onClose={close}><AppCommands commands={[
      { name: 'New task', run: newTask },
      ...views.map((item, index) => ({ name: item, key: `Alt+${index + 1}`, run: () => { setView(item); close() } })),
      { name: 'Toggle projects', key: 'Ctrl+B', run: () => { setLeft(!left); close() } },
      { name: 'Toggle configuration', run: () => { inspect(); close() } },
      { name: 'Snapshot', disabled: !task, run: () => open('snapshot') },
      { name: 'Restore snapshot', disabled: !task, run: () => open('restore') },
      { name: 'Interrupt', key: 'Esc', disabled: !task, run: () => { close(); settings.current.interrupt?.() } },
    ]} /></Modal>}
  </div>
}

type SettingsRef = { current: { interrupt?: () => void; send?: () => void } }
function TaskView({ task, view, dialog, close, node, selectNode, onUpdate, onLogin, notify, report, settings, feed, right, error }: {
  task: Task
  view: View
  dialog: Dialog
  close: () => void
  node: string
  selectNode: (name: string) => void
  onUpdate: (task: Task) => void
  onLogin: () => void
  notify: (message: string, error?: boolean) => void
  report: (error: unknown) => void
  settings: SettingsRef
  feed: Feed
  right: boolean
  error?: string
}) {
  const taskUpdate = useStore(feed, (state) => state.taskUpdate)
  const state = useStore(feed, (item) => item.state) ?? task.state
  const spend = useStore(feed, (item) => item.spent)
  const budgetHit = useStore(feed, (item) => item.budgetHit)
  const [snapshots, setSnapshots] = useState<Snapshot[]>([])
  const [snapshotError, setSnapshotError] = useState('')
  const [draft, setDraft] = useState('')
  const [mode, setMode] = useState<ComposeMode>('steer')
  const [visitedTerminal, setVisitedTerminal] = useState(view === 'Terminal')
  const [pending, setPending] = useState<string | null>(null)
  const currentAction = useRef<string | null>(null)
  const composer = useRef<HTMLTextAreaElement>(null)
  const taskId = task.id
  const version = useStore(feed, (item) => item.snapshotsVersion)
  useEffect(() => connectFeed(taskId, feed, onLogin), [feed, taskId, onLogin])
  useEffect(() => { if (taskUpdate) onUpdate(taskUpdate) }, [taskUpdate, onUpdate])
  useEffect(() => { if (view === 'Terminal') setVisitedTerminal(true) }, [view])
  useEffect(() => {
    const abort = new AbortController()
    void json<Snapshot[]>(taskPath(taskId, 'snapshots'), { signal: abort.signal }).then((result) => { setSnapshots(result); setSnapshotError('') }, (error: unknown) => {
      if (!abort.signal.aborted) setSnapshotError(errorMessage(error))
    })
    return () => abort.abort()
  }, [taskId, version])
  const action = async (name: string, callback: () => Promise<unknown>) => {
    if (currentAction.current && name !== 'interrupt') return
    if (currentAction.current === 'interrupt') return
    currentAction.current = name
    setPending(name)
    try {
      await callback()
    } catch (error) {
      report(error)
    } finally {
      if (currentAction.current === name) { currentAction.current = null; setPending(null) }
    }
  }
  const send = () => {
    const text = draft.trim()
    if (!text) { composer.current?.focus(); return }
    const route = state === 'RUNNING' ? mode : mode === 'follow-up' ? 'follow-up' : 'prompt'
    void action('message', async () => {
      await write(taskPath(taskId, route), { text })
      setDraft((current) => current === draft ? '' : current)
    })
  }
  const interrupt = () => {
    if (state !== 'RUNNING') return
    void action('interrupt', async () => { await write(taskPath(taskId, 'interrupt')); notify('Interrupt sent') })
  }
  useEffect(() => {
    settings.current = { interrupt, send }
    return () => { settings.current = {} }
  })
  const config = (body: Partial<Pick<Task, 'network' | 'engine' | 'budget_usd'>>) => {
    void action('configuration', async () => {
      const response = await write(taskPath(taskId), body, 'PATCH')
      const updated = response.status === 204 ? await json<Task>(taskPath(taskId)) : await response.json() as Task
      onUpdate(updated)
      if (body.budget_usd !== undefined && updated.budget_usd > updated.spent_usd) feed.setState({ budgetHit: false, spent: updated.spent_usd, state: updated.state })
      notify('Configuration updated')
    })
  }
  const restore = (snapshot: Snapshot) => {
    void action('restore', async () => {
      await write(taskPath(taskId, `snapshots/${encodeURIComponent(snapshot.id)}/restore`))
      close()
      notify(`Restored ${snapshot.tag}`)
    })
  }
  const reached = budgetHit || state === 'PAUSED' || (spend ?? task.spent_usd) >= task.budget_usd
  return <>
    <div className="view-area">
      <div className={`view-layer ${view === 'Session' ? 'active' : ''}`} role="tabpanel" aria-labelledby="tab-Session" id="view-Session" inert={view !== 'Session'}>
        <Session feed={feed} task={taskId} visible={view === 'Session'} />
      </div>
      <div className={`view-layer ${view === 'Terminal' ? 'active' : ''}`} role="tabpanel" aria-labelledby="tab-Terminal" id="view-Terminal" inert={view !== 'Terminal'}>
        {visitedTerminal && <Suspense fallback={<div className="empty-state">Loading terminal…</div>}><Terminal task={taskId} nodes={task.nodes} node={node} onSelect={selectNode} /></Suspense>}
      </div>
      <div className={`view-layer ${view === 'Timeline' ? 'active' : ''}`} role="tabpanel" aria-labelledby="tab-Timeline" id="view-Timeline" inert={view !== 'Timeline'}>
        {view === 'Timeline' && <Timeline taskId={taskId} snapshots={snapshots} feed={feed} error={snapshotError} pending={!!pending} restore={restore} />}
      </div>
    </div>
    <form className="composer" onSubmit={(event) => { event.preventDefault(); send() }}>
      <div className="composer-toolbar"><Segments label="Message mode" options={composeModes} value={mode} onChange={setMode} /><ConnectionStatus feed={feed} /></div>
      <div className="input-shell">
        <textarea ref={composer} aria-label="Message agent" placeholder="Message agent…" rows={1} value={draft} onChange={(event) => setDraft(event.target.value)} />
        <button className="icon-button send" aria-label="Send message" title="Send message (Ctrl+Enter)" type="submit" disabled={!draft.trim() || !!pending}><ArrowUp size={16} /></button>
        {reached && <button type="button" className="button replenish numeric" disabled={!!pending} onClick={() => config({ budget_usd: Math.round((task.budget_usd + 1) * 100) / 100 })}>+$1.00</button>}
        <button type="button" className="button danger interrupt" disabled={state !== 'RUNNING' || pending === 'interrupt'} onClick={interrupt}><Square size={11} /> {pending === 'interrupt' || state === 'INTERRUPTING' ? 'Interrupting…' : 'Interrupt'} <Shortcut>Esc</Shortcut></button>
      </div>
    </form>
    <div className="right-drawer task-inspector" inert={!right}><Inspector task={task} feed={feed} pending={!!pending} onConfig={config} onTemplate={(text) => { setDraft(text); composer.current?.focus() }} /></div>
    {dialog === 'snapshot' && <Modal title="Create snapshot" onClose={close} error={error}><form className="dialog-form" onSubmit={(event) => {
      event.preventDefault()
      const tag = String(new FormData(event.currentTarget).get('tag')).trim()
      if (!tag) return
      void action('snapshot', async () => { await write(taskPath(taskId, 'snapshots'), { tag }); close(); notify(`Saved ${tag}`) })
    }}><label>Tag<input name="tag" placeholder="Snapshot tag" required maxLength={128} autoFocus /></label><div className="dialog-actions"><button className="button primary" disabled={!!pending}>{pending === 'snapshot' ? 'Saving…' : 'Create snapshot'}</button></div></form></Modal>}
    {dialog === 'restore' && <Modal title="Restore snapshot" onClose={close} error={error}><div className="dialog-form snapshot-picker">{snapshots.length ? snapshots.map((item) => <button className="button snapshot-option" key={item.id} onClick={() => restore(item)} disabled={!!pending}><RotateCcw size={14} /><span>{item.tag}</span><time className="numeric">{clock(item.at ?? item.created_at)}</time></button>) : <p className={snapshotError ? 'form-error' : 'muted'}>{snapshotError || 'No snapshots'}</p>}</div></Modal>}
  </>
}

const ConnectionStatus = memo(function ConnectionStatus({ feed }: { feed: Feed }) {
  const status = useStore(feed, (state) => state.connection)
  const error = useStore(feed, (state) => state.connectionError)
  return <span className="connection"><span className={`status-dot ${status === 'live' ? 'ok' : 'warn'}`} />{status === 'live' ? 'Live' : status === 'reconnecting' ? 'Reconnecting…' : status === 'unauthorized' ? 'Sign-in required' : 'Connecting…'}{error && <span className="connection-error" title={error}>{error}</span>}</span>
})

function Timeline({ taskId, snapshots, feed, error, pending, restore }: {
  taskId: string
  snapshots: readonly Snapshot[]
  feed: Feed
  error: string
  pending: boolean
  restore: (snapshot: Snapshot) => void
}) {
  const events = useStore(feed, (state) => state.branches)
  const [native, setNative] = useState<Branch[]>([])
  const [cursor, setCursor] = useState('')
  const [next, setNext] = useState('')
  const [readError, setReadError] = useState('')
  useEffect(() => {
    const abort = new AbortController()
    void json<{ entries: Branch[]; next?: string }>(taskPath(taskId, 'session-tree' + (cursor ? '?' + cursor : '')), { signal: abort.signal }).then((page) => {
      if (abort.signal.aborted) return
      setNative((previous) => cursor ? [...previous, ...page.entries] : page.entries)
      setReadError('')
      setNext(page.next ?? '')
    }, (err: unknown) => { if (!abort.signal.aborted) setReadError(errorMessage(err)) })
    return () => abort.abort()
  }, [taskId, cursor])
  const branchById = new Map<string, Branch>(native.map((item) => [item.id, item]))
  for (const branch of events) branchById.set(branch.id, branch)
  const branches = [...branchById.values()]
  const snapshotById = new Map(snapshots.map((item) => [item.id, item]))
  const visited = new Set<string>()
  const depthOf = (parent?: string): number => {
    let current = parent
    let depth = 0
    visited.clear()
    while (current && !visited.has(current) && depth < 8) {
      visited.add(current)
      const entry: Branch | Snapshot | undefined = branchById.get(current) ?? snapshotById.get(current)
      if (!entry) break
      depth++
      current = 'label' in entry ? entry.parent : entry.parent_id
    }
    return depth
  }
  const snapshotByLeaf = new Map(snapshots.filter((item) => item.session_node_id).map((item) => [item.session_node_id, item]))
  const matched = new Set<string>()
  const rows = [...branches.map((branch) => {
    const snapshot = (branch.snapshot && snapshotById.get(branch.snapshot)) || snapshotByLeaf.get(branch.id)
    if (snapshot) matched.add(snapshot.id)
    return { id: `branch:${branch.id}`, label: branch.label, at: branch.at, depth: depthOf(branch.parent), snapshot: snapshot || undefined }
  }), ...snapshots.filter((item) => !matched.has(item.id)).map((item) => ({ id: `snapshot:${item.id}`, label: item.tag, at: item.at ?? item.created_at, depth: depthOf(item.parent_id), snapshot: item }))]
  rows.sort((left, right) => (left.at ?? '').localeCompare(right.at ?? ''))
  return <div className="timeline-scroll" aria-label="Snapshot timeline">
    {(error || readError) && <div role="alert" className="timeline-error form-error">{error || readError}</div>}
    {rows.length ? <div className="timeline-list">{rows.map((row) => {
      const style = { '--depth': row.depth } as React.CSSProperties
      const details = <><span className="timeline-thread" /><span className="timeline-name">{row.label}</span><time className="numeric">{clock(row.at)}</time></>
      const snapshot = row.snapshot
      return snapshot ? <button className="timeline-row" key={row.id} style={style} aria-label={`Restore ${snapshot.tag}`} onClick={() => restore(snapshot)} disabled={pending}>
        {details}<span className="timeline-action"><RotateCcw size={13} /> Restore</span>
      </button> : <div className="timeline-row" key={row.id} style={style}>{details}</div>
    })}</div> : <div className="empty-state"><Copy size={25} /><h2>No snapshots</h2></div>}
    {next && <button className="button" disabled={next === cursor} onClick={() => setCursor(next)}>Load more entries</button>}
  </div>
}
