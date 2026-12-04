import { ArrowUp, Box, ChevronRight, Command, Copy, LogOut, PanelLeft, PanelRight, Plus, RotateCcw, Square } from 'lucide-react'
import { lazy, memo, Suspense, useCallback, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { FormEvent } from 'react'
import { useStore } from 'zustand'
import { ApiError, errorMessage, json, maxTokenLimit, maxUsdLimit, money, request, taskPath, write } from './api'
import type { Snapshot, Task } from './api'
import { AppCommands, DollarBudgets, Inspector, Modal, NewTaskForm, Segments, Shortcut, Sidebar } from './Controls'
import type { CreateTask } from './Controls'
import { readLocation, views, workbenchUrl } from './navigation'
import type { View, WorkbenchLocation } from './navigation'
import { Session } from './Session'
import { connectFeed, createFeed } from './stream'
import type { Feed } from './stream'
import { SnapshotPicker, Timeline } from './Timeline'

const Terminal = lazy(() => import('./Terminal').then(({ Terminal }) => ({ default: Terminal })))
const composeModes = [{ value: 'steer', label: 'Steer' }, { value: 'follow-up', label: 'Follow-up' }] as const
type ComposeMode = (typeof composeModes)[number]['value']
type Dialog = 'create' | 'snapshot' | 'restore' | 'commands' | null

export default function App() {
  const [tasks, setTasks] = useState<Task[]>([])
  const [usdBudgets, setUsdBudgets] = useState(false)
  const [route, setRoute] = useState(readLocation)
  const [status, setStatus] = useState<'loading' | 'login' | 'ready' | 'error'>('loading')
  const [loginError, setLoginError] = useState('')
  const [loginPending, setLoginPending] = useState(false)
  const requests = useRef(0)
  const navigate = useCallback((next: WorkbenchLocation) => {
    const url = workbenchUrl(next)
    if (url !== `${location.pathname}${location.search}${location.hash}`) history.pushState(null, '', url)
    setRoute(next)
  }, [])
  useEffect(() => {
    const followHistory = () => setRoute(readLocation())
    window.addEventListener('popstate', followHistory)
    return () => window.removeEventListener('popstate', followHistory)
  }, [])
  const requireLogin = useCallback(() => { setStatus('login') }, [])
  const refresh = useCallback(async () => {
    const sequence = ++requests.current
    try {
      const response = await request('/tasks')
      const list = await response.json() as Task[]
      if (sequence !== requests.current) return
      setUsdBudgets(response.headers.get('X-Sbox-USD-Budget') !== 'unpriced')
      setTasks(list)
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
    navigate({ task: task.id, view: 'Session' })
  }, [updateTask, navigate])
  const task = route.task ? tasks.find(({ id }) => id === route.task) : tasks[0]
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
  return <DollarBudgets value={usdBudgets}><Workbench task={task} tasks={tasks} route={route} navigate={navigate} onCreate={create} onUpdate={updateTask} onLogin={requireLogin} /></DollarBudgets>
}

function Brand() {
  return <div className="brand"><span className="brand-icon" aria-hidden="true" /> SBOX</div>
}

function Workbench({ task, tasks, route, navigate, onCreate, onUpdate, onLogin }: {
  task?: Task
  tasks: readonly Task[]
  route: WorkbenchLocation
  navigate: (location: WorkbenchLocation) => void
  onCreate: (task: CreateTask) => Promise<void>
  onUpdate: (task: Task) => void
  onLogin: () => void
}) {
  const { view } = route
  const setView = useCallback((next: View) => {
    if (next !== view) navigate({ task: task?.id ?? route.task, view: next })
  }, [navigate, route.task, task?.id, view])
  const [dialog, setDialog] = useState<Dialog>(null)
  const [left, setLeft] = useState(() => window.innerWidth >= 760)
  const [right, setRight] = useState(() => window.innerWidth >= 1040)
  const [notice, setNotice] = useState<{ text: string; error?: boolean } | null>(null)
  const [pendingCreate, setPendingCreate] = useState(false)
  const feed = useMemo(createFeed, [task?.id])
  const settings = useRef<{ interrupt?: () => void; send?: () => void }>({})
  const [nodeSelection, setNodeSelection] = useState<{ task?: string; node?: string }>({})
  const node = task?.nodes.find((item) => item.name === nodeSelection.node && task.id === nodeSelection.task)?.name ?? task?.nodes[0]?.name ?? ''
  const checkpointReason = !task ? 'Select a task' : task.engine !== 'pi' ? 'Conversation checkpoints require Pi' :
    !task.nodes.length || task.nodes.some((item) => item.level !== 'L2') ? 'Checkpoints require L2 nodes' : undefined
  const selectNode = useCallback((name: string) => setNodeSelection({ task: task?.id, node: name }), [task?.id])
  const close = useCallback(() => setDialog(null), [])
  const completeDialog = useCallback((expected: Dialog) => setDialog((current) => current === expected ? null : current), [])
  const notify = useCallback((text: string, error?: boolean) => setNotice({ text, error }), [])
  const report = useCallback((error: unknown) => {
    if (error instanceof ApiError && error.status === 401) onLogin()
    else notify(errorMessage(error), true)
  }, [notify, onLogin])
  const open = (next: Dialog) => { setNotice(null); setDialog(next) }
  useLayoutEffect(() => {
    close()
    setNotice(null)
  }, [task?.id, close])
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
      if (event.key === 'Escape' && event.target instanceof Element && event.target.closest('.terminal-screen,input,textarea,select,[contenteditable=true]')) return
      if (event.key === 'Escape' && task) { event.preventDefault(); event.stopPropagation(); settings.current.interrupt?.() }
    }
    document.addEventListener('keydown', keys, true)
    return () => document.removeEventListener('keydown', keys, true)
  }, [dialog, setView, task])
  const inspect = () => setRight((previous) => !previous)
  const newTask = () => open('create')
  const changeTask = (id: string) => { navigate({ task: id, view: 'Session' }); close(); setNotice(null) }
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
            {views.map((item) => <button id={`tab-${item}`} key={item} role="tab" aria-selected={view === item} aria-controls={task ? `view-${item}` : undefined} tabIndex={view === item ? 0 : -1} onClick={() => setView(item)}>{item}</button>)}
          </div>
          <div className="snapshot-actions">
            {task && <button className="button" disabled={task.state==="RUNNING" || task.state==="INTERRUPTING"} onClick={() => { void write(taskPath(task.id,"release")).then(() => setNotice({text:"Released task resources",error:false}), err=>setNotice({text:errorMessage(err),error:true})) }}>Release resources</button>}
            <button className="button" disabled={!!checkpointReason} title={checkpointReason} onClick={() => open('snapshot')}><Copy size={14} /> <span>Snapshot</span></button>
            <button className="button" disabled={!!checkpointReason} title={checkpointReason} onClick={() => open('restore')}><RotateCcw size={14} /> <span>Restore</span></button>
          </div>
        </div>
        {task ? <TaskView key={task.id} task={task} view={view} linkedSnapshot={route.snapshot} navigate={navigate} dialog={dialog} close={close} completeDialog={completeDialog} node={node} selectNode={selectNode} onUpdate={onUpdate} onLogin={onLogin} notify={notify} report={report} settings={settings} feed={feed} right={right} error={notice?.error ? notice.text : undefined} /> :
          <div className="view-area"><div className="empty-state"><Box size={29} /><h1>{route.task ? 'Task unavailable' : 'Create a task'}</h1>{route.task && tasks[0] ? <button className="button" onClick={() => changeTask(tasks[0]!.id)}>Open latest task</button> : <button className="button primary" onClick={newTask}><Plus size={15} /> New task</button>}</div></div>}
    {notice && !(dialog && notice.error) && <div className={`toast ${notice.error ? 'toast-error' : ''}`} role={notice.error ? 'alert' : 'status'}><span>{notice.text}</span><button className="icon-button" onClick={() => setNotice(null)} aria-label="Dismiss notification">×</button></div>}
      </main>
    </div>
    {!task && <div className={`right-drawer empty-inspector ${right ? 'open' : ''}`} inert={!right}><Inspector feed={feed} pending={false} onConfig={() => {}} onTemplate={() => {}} /></div>}
    {dialog === 'create' && <Modal title="New task" onClose={close} error={notice?.error ? notice.text : undefined}><NewTaskForm pending={pendingCreate} onCreate={(options) => {
      if (pendingCreate) return
      setPendingCreate(true)
      void onCreate(options).then(() => completeDialog('create'), report).finally(() => setPendingCreate(false))
    }} /></Modal>}
    {dialog === 'commands' && <Modal title="Commands" onClose={close}><AppCommands commands={[
      { name: 'New task', run: newTask },
      ...views.map((item, index) => ({ name: item, key: `Alt+${index + 1}`, run: () => { setView(item); close() } })),
      { name: 'Toggle projects', key: 'Ctrl+B', run: () => { setLeft(!left); close() } },
      { name: 'Toggle configuration', run: () => { inspect(); close() } },
      { name: 'Snapshot', disabled: !!checkpointReason, run: () => open('snapshot') },
      { name: 'Restore snapshot', disabled: !!checkpointReason, run: () => open('restore') },
      { name: 'Interrupt', key: 'Esc', disabled: !task, run: () => { close(); settings.current.interrupt?.() } },
    ]} /></Modal>}
  </div>
}

type SettingsRef = { current: { interrupt?: () => void; send?: () => void } }
function TaskView({ task, view, linkedSnapshot, navigate, dialog, close, completeDialog, node, selectNode, onUpdate, onLogin, notify, report, settings, feed, right, error }: {
  task: Task
  view: View
  linkedSnapshot?: string
  navigate: (location: WorkbenchLocation) => void
  dialog: Dialog
  close: () => void
  completeDialog: (expected: Dialog) => void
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
  const checkpointError = useStore(feed, (item) => item.checkpointError)
  const [snapshots, setSnapshots] = useState<Snapshot[]>([])
  const [snapshotError, setSnapshotError] = useState('')
  const [snapshotsLoaded, setSnapshotsLoaded] = useState(false)
  const [draft, setDraft] = useState('')
  const lastSubmitted = useRef('')
  const [mode, setMode] = useState<ComposeMode>('steer')
  const [visitedTerminal, setVisitedTerminal] = useState(view === 'Terminal')
  const [visitedTimeline, setVisitedTimeline] = useState(view === 'Timeline')
  const [pending, setPending] = useState<string | null>(null)
  const currentAction = useRef<string | null>(null)
  const mounted = useRef(false)
  const [collapseComposer, setCollapseComposer] = useState(false)
  const composer = useRef<HTMLTextAreaElement>(null)
  const taskId = task.id
  const version = useStore(feed, (item) => item.snapshotsVersion)
  const needsSnapshots = visitedTimeline || view === 'Timeline' || dialog === 'restore'
  const tokenLimit = task.token_limit ?? 0
  const usdLimit = task.budget_usd ?? 0
  const usdBudgets = useContext(DollarBudgets)
  const tokensReached = tokenLimit > 0 && (task.used_tokens ?? 0) + (task.estimated_tokens ?? 0) >= tokenLimit
  const costReached = usdLimit > 0 && (spend ?? task.spent_usd ?? 0) >= usdLimit
  const reached = budgetHit || state === 'PAUSED' || costReached || tokensReached
  const blocked = state === 'PAUSED' ? task.blocked_reservation : undefined
  const availableTokens = Math.max(0, tokenLimit - (task.used_tokens ?? 0) - (task.estimated_tokens ?? 0) - (task.reserved_tokens ?? 0))
  const availableUsd = Math.max(0, usdLimit - (spend ?? task.spent_usd ?? 0) - (task.reserved_usd ?? 0))
  const tokenShortfall = blocked ? Math.max(0, blocked.tokens - availableTokens) : 0
  const usdShortfall = blocked && usdLimit > 0 ? Math.max(0, Math.ceil(((blocked.usd ?? 0) - availableUsd) * 100 - 1e-8) / 100) : 0
  const resumeFunded = !!blocked && !tokensReached && !costReached && !tokenShortfall && !usdShortfall
  const tokenIncrement = Math.min(tokenShortfall || 100000, maxTokenLimit - tokenLimit)
  const usdIncrement = Math.min(usdShortfall || 1, Math.round((maxUsdLimit - usdLimit) * 100) / 100)
  const canAddTokens = reached && tokenLimit > 0 && tokenIncrement > 0 && (blocked ? tokenShortfall > 0 : !costReached || tokensReached)
  const canAddUsd = usdBudgets && reached && usdLimit > 0 && usdIncrement > 0 && (blocked ? usdShortfall > 0 : !tokensReached || costReached)
  useLayoutEffect(() => {
    mounted.current = true
    return () => { mounted.current = false }
  }, [])
  useEffect(() => connectFeed(taskId, feed, onLogin), [feed, taskId, onLogin])
  useEffect(() => { if (taskUpdate) onUpdate(taskUpdate) }, [taskUpdate, onUpdate])
  useEffect(() => { if (view === 'Terminal') setVisitedTerminal(true) }, [view])
  useEffect(() => { if (view === 'Timeline') setVisitedTimeline(true) }, [view])
  useEffect(() => {
    if (!needsSnapshots) return
    const abort = new AbortController()
    void json<Snapshot[]>(taskPath(taskId, 'snapshots'), { signal: abort.signal }).then((result) => {
      if (abort.signal.aborted) return
      setSnapshots(result)
      setSnapshotsLoaded(true)
      setSnapshotError('')
    }, (error: unknown) => {
      if (!abort.signal.aborted) { setSnapshotsLoaded(true); setSnapshotError(errorMessage(error)) }
    })
    return () => abort.abort()
  }, [taskId, version, needsSnapshots])
  const action = async (name: string, callback: () => Promise<unknown>) => {
    if (currentAction.current && name !== 'interrupt') return
    if (currentAction.current === 'interrupt') return
    currentAction.current = name
    setPending(name)
    try {
      await callback()
    } catch (error) {
      if (mounted.current) report(error)
    } finally {
      if (currentAction.current === name) { currentAction.current = null; if (mounted.current) setPending(null) }
    }
  }
  const send = () => {
    const text = draft.trim()
    if (!text) { composer.current?.focus(); return }
    if (reached || state === 'INTERRUPTING') return
    const route = state === 'RUNNING' ? mode : 'prompt'
    void action('message', async () => {
      await write(taskPath(taskId, route), { text })
      lastSubmitted.current = text
      if (mounted.current) setDraft((current) => current === draft ? '' : current)
    })
  }
  const interrupt = () => {
    if (state !== 'RUNNING') return
    void action('interrupt', async () => { await write(taskPath(taskId, 'interrupt')); if (mounted.current) notify('Interrupt sent') })
  }
  useEffect(() => {
    settings.current = { interrupt, send }
    return () => { settings.current = {} }
  })
  const config = (body: Partial<Pick<Task, 'network' | 'engine' | 'budget_usd' | 'token_limit'>> & { resume?: boolean }) => {
    void action('configuration', async () => {
      const response = await write(taskPath(taskId), body, 'PATCH')
      const updated = response.status === 204 ? await json<Task>(taskPath(taskId)) : await response.json() as Task
      onUpdate(updated)
      const changedLimit = body.resume || body.budget_usd !== undefined || body.token_limit !== undefined
      const replenished = changedLimit && reached && updated.state === 'IDLE'
      if (changedLimit && updated.state !== 'PAUSED') feed.setState({ budgetHit: false, spent: updated.spent_usd ?? 0, state: updated.state })
      if (!mounted.current) return
      if (replenished) {
        const previous = lastSubmitted.current
        setDraft((current) => current || previous)
        composer.current?.focus()
      }
      notify(replenished ? 'Quota updated. Ready to retry.' : 'Configuration updated')
    })
  }
  const restore = (snapshot: Snapshot, fromPicker = false) => {
    if (!window.confirm(`Restore “${snapshot.tag}” and replace the current workspace, session and node memory?`)) return
    void action('restore', async () => {
      await write(taskPath(taskId, `snapshots/${encodeURIComponent(snapshot.id)}/restore`))
      if (!mounted.current) return
      if (fromPicker) completeDialog('restore')
      notify(`Restored ${snapshot.tag}`)
    })
  }
  return <>
    <div className="view-area">
      <div className={`view-layer ${view === 'Session' ? 'active' : ''}`} role="tabpanel" aria-labelledby="tab-Session" id="view-Session" inert={view !== 'Session'}>
        <Session feed={feed} task={taskId} visible={view === 'Session'} />
      </div>
      <div className={`view-layer ${view === 'Terminal' ? 'active' : ''}`} role="tabpanel" aria-labelledby="tab-Terminal" id="view-Terminal" inert={view !== 'Terminal'}>
        {visitedTerminal && <Suspense fallback={<div className="empty-state">Loading terminal…</div>}><Terminal task={taskId} nodes={task.nodes} node={node} onSelect={selectNode} /></Suspense>}
      </div>
      <div className={`view-layer ${view === 'Timeline' ? 'active' : ''}`} role="tabpanel" aria-labelledby="tab-Timeline" id="view-Timeline" inert={view !== 'Timeline'}>
        {(visitedTimeline || view === 'Timeline') && <Timeline taskId={taskId} visible={view === 'Timeline'} snapshots={snapshots} loaded={snapshotsLoaded} feed={feed} error={snapshotError || checkpointError} pending={!!pending || task.engine !== 'pi' || !task.nodes.length || task.nodes.some((item) => item.level !== 'L2') || state === 'RUNNING' || state === 'INTERRUPTING' || state === 'PAUSED'} head={task.snapshot_id} linkedSnapshot={linkedSnapshot} restore={restore} navigate={navigate} />}
      </div>
    </div>
    <form className="composer" onSubmit={(event) => { event.preventDefault(); send() }}>
      <div className="composer-toolbar"><Segments label="Message mode" options={composeModes} value={mode} onChange={setMode} />{view !== 'Session' && <button type="button" className="composer-toggle" aria-expanded={!collapseComposer} onClick={() => setCollapseComposer(!collapseComposer)}>{collapseComposer ? 'Show composer' : 'Hide composer'}</button>}<ConnectionStatus feed={feed} /></div>
      <div style={view !== 'Session' && collapseComposer ? {display:"none"} : undefined} className="input-shell">
        <textarea ref={composer} aria-label="Message agent" placeholder="Message agent…" rows={1} value={draft} onChange={(event) => setDraft(event.target.value)} />
        <button className="icon-button send" aria-label="Send message" title="Send message (Ctrl+Enter)" type="submit" disabled={!draft.trim() || !!pending || reached || state === 'INTERRUPTING'}><ArrowUp size={16} /></button>
        {resumeFunded && <button type="button" className="button replenish" disabled={!!pending} onClick={() => config({ resume: true })}>Resume</button>}
        {canAddTokens && <button type="button" className="button replenish numeric" disabled={!!pending} onClick={() => config({ token_limit: tokenLimit + tokenIncrement })}>+{tokenIncrement.toLocaleString()} tokens</button>}
        {canAddUsd && <button type="button" className="button replenish numeric" disabled={!!pending} onClick={() => config({ budget_usd: Math.round((usdLimit + usdIncrement) * 100) / 100 })}>+{money(usdIncrement)}</button>}
        <button type="button" className="button danger interrupt" disabled={state !== 'RUNNING' || pending === 'interrupt'} onClick={interrupt}><Square size={11} /> {pending === 'interrupt' || state === 'INTERRUPTING' ? 'Interrupting…' : 'Interrupt'} <Shortcut>Esc</Shortcut></button>
      </div>
    </form>
    <div className="right-drawer task-inspector" inert={!right}><Inspector task={task} feed={feed} pending={!!pending} onConfig={config} onTemplate={(text) => { setDraft(text); composer.current?.focus() }} /></div>
    {dialog === 'snapshot' && <Modal title="Create snapshot" onClose={close} error={error}><form className="dialog-form" onSubmit={(event) => {
      event.preventDefault()
      const tag = String(new FormData(event.currentTarget).get('tag')).trim()
      if (!tag) return
      void action('snapshot', async () => {
        await write(taskPath(taskId, 'snapshots'), { tag })
        if (mounted.current) { completeDialog('snapshot'); notify(`Saved ${tag}`) }
      })
    }}><label>Tag<input name="tag" placeholder="Snapshot tag" required maxLength={128} autoFocus /></label><div className="dialog-actions"><button className="button primary" disabled={!!pending}>{pending === 'snapshot' ? 'Saving…' : 'Create snapshot'}</button></div></form></Modal>}
    {dialog === 'restore' && <Modal title="Restore snapshot" onClose={close} error={error}><SnapshotPicker snapshots={snapshots} loaded={snapshotsLoaded} error={snapshotError} pending={!!pending} restore={(snapshot) => restore(snapshot, true)} /></Modal>}
  </>
}

const ConnectionStatus = memo(function ConnectionStatus({ feed }: { feed: Feed }) {
  const status = useStore(feed, (state) => state.connection)
  const error = useStore(feed, (state) => state.connectionError)
  return <span className="connection"><span className={`status-dot ${status === 'live' ? 'ok' : 'warn'}`} />{status === 'live' ? 'Live' : status === 'reconnecting' ? 'Reconnecting…' : status === 'unauthorized' ? 'Sign-in required' : 'Connecting…'}{error && <span className="connection-error" title={error}>{error}</span>}</span>
})
