import {
  Activity,
  Camera,
  Command,
  Eye,
  EyeOff,
  FolderTree,
  GitBranch,
  LogOut,
  Moon,
  PanelLeft,
  Pencil,
  Plus,
  Sun,
  Terminal as TerminalIcon,
  Upload,
  X,
} from 'lucide-react'
import {
  lazy,
  Suspense,
  useCallback,
  useContext,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
} from 'react'
import type { DragEvent, FormEvent } from 'react'
import { useStore } from 'zustand'
import {
  ApiError,
  errorMessage,
  isMasterTask,
  json,
  request,
  taskPath,
  write,
} from './api'
import type { Snapshot, Task } from './api'
import { Composer } from './Composer'
import type { ComposeMode } from './Composer'
import { Badge, ConfirmModal, Modal, ToastHost, Tooltip, pushToast } from './components/ui'
import { AppCommands, DollarBudgets, NewTaskModal, Sidebar } from './Controls'
import type { CreateTask } from './Controls'
import { Files } from './Files'
import { PANEL_LABELS, taskStateLabel } from './i18n'
import { Inspector } from './Inspector'
import { Models, SettingsModal } from './Models'
import type { Model, SettingsTab } from './Models'
import { panelToView, readLocation, workbenchUrl } from './navigation'
import type { DrawerPanel, WorkbenchLocation } from './navigation'
import { BoardBanner, Session } from './Session'
import { connectFeed, createFeed } from './stream'
import { SnapshotPicker, Timeline } from './Timeline'
import { useWorkbench } from './useWorkbench'
import type { Board } from './useWorkbench'

const Terminal = lazy(() => import('./Terminal').then(({ Terminal }) => ({ default: Terminal })))

type Theme = 'dark' | 'light'
type Dialog = 'create' | 'snapshot' | 'restore' | 'commands' | null

function readInitialTheme(): Theme {
  try {
    const saved = localStorage.getItem('sbox.theme')
    if (saved === 'light' || saved === 'dark') return saved
  } catch {
    // 忽略存储异常
  }
  return 'dark'
}

function taskBadgeTone(state?: Task['state']): 'ok' | 'warn' | 'danger' | 'muted' {
  switch (state) {
    case 'RUNNING':
      return 'ok'
    case 'QUEUED':
    case 'INTERRUPTING':
    case 'PAUSED':
      return 'warn'
    case 'FAILED':
      return 'danger'
    default:
      return 'muted'
  }
}

export default function App() {
  const [theme, setTheme] = useState<Theme>(readInitialTheme)
  const [tasks, setTasks] = useState<Task[]>([])
  const [usdBudgets, setUsdBudgets] = useState(false)
  const [route, setRoute] = useState(readLocation)
  const [status, setStatus] = useState<'loading' | 'login' | 'ready' | 'error'>('loading')
  const [loginError, setLoginError] = useState('')
  const [loginPending, setLoginPending] = useState(false)
  const [showPassword, setShowPassword] = useState(false)
  const requests = useRef(0)

  useLayoutEffect(() => {
    document.documentElement.dataset.theme = theme
    try {
      localStorage.setItem('sbox.theme', theme)
    } catch {
      // 忽略存储异常
    }
  }, [theme])

  const toggleTheme = useCallback(() => {
    setTheme((prev) => (prev === 'dark' ? 'light' : 'dark'))
  }, [])

  const navigate = useCallback((next: WorkbenchLocation) => {
    const url = workbenchUrl(next)
    if (url !== `${location.pathname}${location.search}${location.hash}`) {
      history.pushState(null, '', url)
    }
    setRoute(next)
  }, [])

  useEffect(() => {
    const followHistory = () => setRoute(readLocation())
    window.addEventListener('popstate', followHistory)
    return () => window.removeEventListener('popstate', followHistory)
  }, [])

  const requireLogin = useCallback(() => {
    setStatus('login')
  }, [])

  const refresh = useCallback(async () => {
    const sequence = ++requests.current
    try {
      const response = await request('/tasks')
      const list = (await response.json()) as Task[]
      if (sequence !== requests.current) return
      setUsdBudgets(response.headers.get('X-Sbox-USD-Budget') !== 'unpriced')
      setTasks(list)
      setStatus('ready')
    } catch (error) {
      if (sequence !== requests.current) return
      if (error instanceof ApiError && error.status === 401) setStatus('login')
      else {
        setLoginError(errorMessage(error))
        setStatus('error')
      }
    }
  }, [])

  useEffect(() => {
    void refresh()
  }, [refresh])

  const authenticate = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (loginPending) return
    const password = String(new FormData(event.currentTarget).get('password') ?? '')
    setLoginPending(true)
    setLoginError('')
    try {
      await write('/login', { password })
      await refresh()
    } catch (error) {
      setLoginError(errorMessage(error))
    } finally {
      setLoginPending(false)
    }
  }

  const updateTask = useCallback((task: Task) => {
    setTasks((previous) =>
      previous.some(({ id }) => id === task.id)
        ? previous.map((current) => (current.id === task.id ? task : current))
        : [...previous, task],
    )
  }, [])

  const create = useCallback(
    async (config: CreateTask) => {
      const response = await write('/tasks', config)
      const task = (await response.json()) as Task
      updateTask(task)
      navigate({ task: task.id, panel: null, view: 'Session' })
      pushToast(`已创建会话「${task.name}」`, { tone: 'ok' })
    },
    [updateTask, navigate],
  )

  const remove = useCallback((id: string) => setTasks((list) => list.filter((t) => t.id !== id)), [])
  const index = useWorkbench(status === 'ready', refresh, updateTask, remove)
  const [models, setModels] = useState<Model[]>([])
  const [modelError, setModelError] = useState('')
  const refreshModels = useCallback(async () => {
    try {
      setModels(await json<Model[]>('/models'))
      setModelError('')
    } catch (e) {
      setModelError(errorMessage(e))
      throw e
    }
  }, [])

  useEffect(() => {
    if (status === 'ready') void refreshModels().catch(() => {})
  }, [status, refreshModels])

  const task = route.task
    ? tasks.find(({ id }) => id === route.task)
    : tasks.find((t) => isMasterTask(t)) ?? tasks[0]

  if (status !== 'ready') {
    return (
      <div className="sbox-shell">
        <header className="sbox-topbar">
          <div className="flex items-center gap-2 text-[13px] font-semibold tracking-tight">
            <span className="flex h-5 w-5 items-center justify-center rounded-[5px] bg-[var(--accent-indigo)] text-[11px] font-bold text-white">
              S
            </span>
            <span>SBOX</span>
            <span className="text-[11.5px] font-normal text-[var(--text-muted)]">Workbench</span>
          </div>
          <Tooltip content={theme === 'dark' ? '切换浅色主题' : '切换深色主题'} placement="bottom">
            <button type="button" className="sbox-icon-btn" onClick={toggleTheme} aria-label="切换主题">
              {theme === 'dark' ? <Sun size={15} /> : <Moon size={15} />}
            </button>
          </Tooltip>
        </header>

        <div className="flex flex-1 items-center justify-center p-6">
          {status === 'login' ? (
            <form
              className="w-full max-w-[356px] rounded-[10px] border border-[var(--border-default)] bg-[var(--bg-surface-1)] p-6"
              style={{ boxShadow: 'var(--shadow-floating)' }}
              onSubmit={(event) => void authenticate(event)}
            >
              <div className="flex items-center gap-2.5">
                <span className="flex h-7 w-7 items-center justify-center rounded-[6px] bg-[var(--accent-indigo)] text-[12px] font-bold text-white">
                  S
                </span>
                <div>
                  <h1 className="text-[14.5px] font-semibold tracking-tight text-[var(--text-primary)]">
                    连接 SBOX 工作台
                  </h1>
                  <p className="text-[11.5px] text-[var(--text-secondary)]">本地隔离沙箱与安全研究控制台</p>
                </div>
              </div>

              <label className="mt-5 flex flex-col gap-1.5 text-[12px] text-[var(--text-secondary)]">
                <span>登录密码</span>
                <div className="relative flex items-center">
                  <input
                    className="sbox-input w-full pr-9"
                    name="password"
                    type={showPassword ? 'text' : 'password'}
                    placeholder="输入工作台登录密码…"
                    autoComplete="current-password"
                    spellCheck={false}
                    required
                    autoFocus
                  />
                  <button
                    type="button"
                    aria-label={showPassword ? '隐藏密码' : '显示密码'}
                    onClick={() => setShowPassword((v) => !v)}
                    className="absolute right-2 flex h-6 w-6 items-center justify-center rounded-[4px] text-[var(--text-muted)] hover:text-[var(--text-primary)]"
                  >
                    {showPassword ? <EyeOff size={14} /> : <Eye size={14} />}
                  </button>
                </div>
              </label>

              {loginError && (
                <div
                  className="mt-3 rounded-[6px] border border-[color-mix(in_srgb,var(--status-danger)_38%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-danger)_9%,transparent)] px-2.5 py-1.5 text-[12px] text-[var(--status-danger)]"
                  role="alert"
                >
                  {loginError}
                </div>
              )}

              <button type="submit" className="sbox-btn sbox-btn-primary mt-4 w-full" disabled={loginPending}>
                {loginPending ? '正在验证连接…' : '登录工作台'}
              </button>
            </form>
          ) : status === 'error' ? (
            <div className="flex max-w-[360px] flex-col items-center gap-2.5 rounded-[10px] border border-[var(--border-default)] bg-[var(--bg-surface-1)] p-6 text-center">
              <h2 className="text-[14.5px] font-semibold text-[var(--text-primary)]">无法连接到 SBOX 服务</h2>
              <p className="text-[12px] text-[var(--status-danger)]" role="alert">
                {loginError}
              </p>
              <button type="button" className="sbox-btn mt-1" onClick={() => void refresh()}>
                重试连接
              </button>
            </div>
          ) : (
            <span role="status" className="text-[12.5px] text-[var(--text-secondary)]">
              正在连接 SBOX 工作台…
            </span>
          )}
        </div>
        <ToastHost />
      </div>
    )
  }

  return (
    <Models value={models}>
      <DollarBudgets value={usdBudgets}>
        <Workbench
          theme={theme}
          toggleTheme={toggleTheme}
          index={index.data}
          globalError={index.error || modelError}
          refreshModels={refreshModels}
          remove={remove}
          task={task}
          tasks={tasks}
          route={route}
          navigate={navigate}
          onCreate={create}
          onUpdate={updateTask}
          onLogin={requireLogin}
        />
        <ToastHost />
      </DollarBudgets>
    </Models>
  )
}

function Workbench({
  theme,
  toggleTheme,
  index,
  globalError,
  refreshModels,
  remove,
  task,
  tasks,
  route,
  navigate,
  onCreate,
  onUpdate,
  onLogin,
}: {
  theme: Theme
  toggleTheme: () => void
  task?: Task
  index: { unread: number; boards: Record<string, Board>; kernel_profiles: string[]; mesh_ips: string[] }
  globalError: string
  refreshModels: () => Promise<void>
  remove: (id: string) => void
  tasks: readonly Task[]
  route: WorkbenchLocation
  navigate: (location: WorkbenchLocation) => void
  onCreate: (task: CreateTask) => Promise<void>
  onUpdate: (task: Task) => void
  onLogin: () => void
}) {
  const models = useContext(Models)
  const usdBudgets = useContext(DollarBudgets)

  const [leftOpen, setLeftOpen] = useState(() => window.innerWidth >= 820)
  const [drawerWidth, setDrawerWidth] = useState(420)
  const [draggingDrawer, setDraggingDrawer] = useState(false)
  const [stageDragOver, setStageDragOver] = useState(false)
  const stageDragDepth = useRef(0)

  const [dialog, setDialog] = useState<Dialog>(null)
  const [settingsOpen, setSettingsOpen] = useState(false)
  const [settingsTab, setSettingsTab] = useState<SettingsTab>('models')
  const [pendingCreate, setPendingCreate] = useState(false)
  const [createError, setCreateError] = useState('')
  const [deleteTarget, setDeleteTarget] = useState<Task | null>(null)
  const [restoreTarget, setRestoreTarget] = useState<{ snapshot: Snapshot; fromPicker: boolean } | null>(null)

  // 顶栏内联重命名状态（仅 Worker）
  const [renaming, setRenaming] = useState(false)
  const [renameValue, setRenameValue] = useState('')

  // 每任务草稿、待发图片与已发消息历史（支持 ↑ 键快速唤回）
  const [drafts, setDrafts] = useState(() => new Map<string, string>())
  const [imageDrafts, setImageDrafts] = useState(() => new Map<string, string[]>())
  const [sentHistories, setSentHistories] = useState(() => new Map<string, string[]>())
  const [nodeSelection, setNodeSelection] = useState<{ task?: string; node?: string }>({})

  const activePanel: DrawerPanel | null = route.panel ?? null

  const setPanel = useCallback(
    (next: DrawerPanel | null) => {
      navigate({
        task: task?.id ?? route.task,
        panel: next,
        view: panelToView(next),
        snapshot: next === 'timeline' ? route.snapshot : undefined,
      })
    },
    [navigate, route.snapshot, route.task, task?.id],
  )

  const togglePanel = useCallback(
    (target: DrawerPanel) => {
      setPanel(activePanel === target ? null : target)
    },
    [activePanel, setPanel],
  )

  const updateDraft = useCallback((id: string, change: string | ((previous: string) => string)) => {
    setDrafts((previous) => {
      const prior = previous.get(id) ?? ''
      const value = typeof change === 'string' ? change : change(prior)
      if (value === prior) return previous
      const next = new Map(previous)
      if (value) next.set(id, value)
      else next.delete(id)
      return next
    })
  }, [])

  const updateImages = useCallback((id: string, change: (previous: string[]) => string[]) => {
    setImageDrafts((previous) => {
      const next = new Map(previous)
      const images = change(next.get(id) ?? [])
      if (images.length) next.set(id, images)
      else next.delete(id)
      return next
    })
  }, [])

  const pushSentHistory = useCallback((id: string, text: string) => {
    setSentHistories((previous) => {
      const list = previous.get(id) ?? []
      if (list[list.length - 1] === text) return previous
      const next = new Map(previous)
      next.set(id, [...list.slice(-29), text])
      return next
    })
  }, [])

  const feed = useMemo(createFeed, [task?.id])
  const liveState = useStore(feed, (s) => s.state) ?? task?.state
  const taskUpdate = useStore(feed, (s) => s.taskUpdate)
  const checkpointError = useStore(feed, (s) => s.checkpointError)
  const filesVersion = useStore(feed, (s) => s.filesVersion)
  const deliverablesVersion = useStore(feed, (s) => s.deliverablesVersion)
  const reportsVersion = useStore(feed, (s) => s.reportsVersion)
  const snapshotsVersion = useStore(feed, (s) => s.snapshotsVersion)

  const lastCounterSync = useRef(0)
  const pendingCounterTask = useRef<Task | null>(null)
  const counterTimer = useRef<number | undefined>(undefined)
  useEffect(() => {
    if (!taskUpdate) return
    const structuralChanged =
      !task ||
      task.id !== taskUpdate.id ||
      task.state !== taskUpdate.state ||
      task.name !== taskUpdate.name ||
      task.model_id !== taskUpdate.model_id ||
      task.thinking_level !== taskUpdate.thinking_level ||
      task.network !== taskUpdate.network ||
      task.engine !== taskUpdate.engine ||
      task.nodes.length !== taskUpdate.nodes.length ||
      task.nodes.some((n, i) => n.state !== taskUpdate.nodes[i]?.state)
    const now = performance.now()
    if (structuralChanged || now - lastCounterSync.current >= 1000) {
      lastCounterSync.current = now
      pendingCounterTask.current = null
      if (counterTimer.current !== undefined) {
        clearTimeout(counterTimer.current)
        counterTimer.current = undefined
      }
      onUpdate(taskUpdate)
      return
    }
    pendingCounterTask.current = taskUpdate
    if (counterTimer.current === undefined) {
      counterTimer.current = window.setTimeout(() => {
        counterTimer.current = undefined
        if (pendingCounterTask.current) {
          lastCounterSync.current = performance.now()
          onUpdate(pendingCounterTask.current)
          pendingCounterTask.current = null
        }
      }, 1000 - (now - lastCounterSync.current))
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [taskUpdate, onUpdate])
  useEffect(
    () => () => {
      if (counterTimer.current !== undefined) clearTimeout(counterTimer.current)
    },
    [],
  )

  useEffect(() => {
    if (!task) return
    return connectFeed(task.id, feed, onLogin)
  }, [feed, task?.id, onLogin])

  const selectedNode =
    task?.nodes.find((item) => item.name === nodeSelection.node && task.id === nodeSelection.task)?.name ??
    task?.nodes[0]?.name ??
    ''

  const selectNode = useCallback(
    (name: string) => setNodeSelection({ task: task?.id, node: name }),
    [task?.id],
  )

  const openNodeTerminal = useCallback(
    (name: string) => {
      selectNode(name)
      setPanel('terminal')
    },
    [selectNode, setPanel],
  )

  const checkpointReason = !task
    ? '请先选择会话'
    : task.engine !== 'pi'
      ? '会话快照仅支持 Pi 引擎'
      : !task.nodes.length || task.nodes.some((item) => item.level !== 'L2')
        ? '会话快照仅支持 L2 节点拓扑'
        : undefined

  // 快照列表按需拉取
  const [snapshots, setSnapshots] = useState<Snapshot[]>([])
  const [snapshotsLoaded, setSnapshotsLoaded] = useState(false)
  const [snapshotError, setSnapshotError] = useState('')
  const needsSnapshots = activePanel === 'timeline' || dialog === 'restore'

  useEffect(() => {
    if (!task || !needsSnapshots) return
    const abort = new AbortController()
    void json<Snapshot[]>(taskPath(task.id, 'snapshots'), { signal: abort.signal }).then(
      (result) => {
        if (abort.signal.aborted) return
        setSnapshots(result)
        setSnapshotsLoaded(true)
        setSnapshotError('')
      },
      (error: unknown) => {
        if (!abort.signal.aborted) {
          setSnapshotsLoaded(true)
          setSnapshotError(errorMessage(error))
        }
      },
    )
    return () => abort.abort()
  }, [task?.id, snapshotsVersion, needsSnapshots])

  // 全局错误提示
  useEffect(() => {
    if (globalError) pushToast(globalError, { tone: 'danger', id: 'global-error' })
  }, [globalError])

  // 切换任务时收起内联重命名与拖放态
  useEffect(() => {
    setRenaming(false)
    setDialog(null)
    stageDragDepth.current = 0
    setStageDragOver(false)
  }, [task?.id])

  // 组件卸载时确保移除 body.sbox-resizing
  useEffect(() => () => document.body.classList.remove('sbox-resizing'), [])

  // 右侧抽屉拖拽调宽 (320-680px)，严格防文字误选
  const startDrawerResize = (e: React.MouseEvent<HTMLDivElement>) => {
    e.preventDefault()
    const startX = e.clientX
    const startW = drawerWidth
    setDraggingDrawer(true)
    document.body.classList.add('sbox-resizing')
    const onMove = (ev: MouseEvent) => {
      const next = Math.min(680, Math.max(320, startW + (startX - ev.clientX)))
      setDrawerWidth(next)
    }
    const onUp = () => {
      setDraggingDrawer(false)
      document.body.classList.remove('sbox-resizing')
      window.removeEventListener('mousemove', onMove)
      window.removeEventListener('mouseup', onUp)
    }
    window.addEventListener('mousemove', onMove)
    window.addEventListener('mouseup', onUp)
  }

  // 全局快捷键（取消裸 Esc 误杀任务）
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      const mod = event.metaKey || event.ctrlKey
      const key = event.key.toLowerCase()
      if (mod && key === 'k') {
        event.preventDefault()
        setDialog((cur) => (cur === 'commands' ? null : 'commands'))
        return
      }
      if (mod && key === 'n') {
        event.preventDefault()
        setCreateError('')
        setDialog('create')
        return
      }
      if (mod && key === 'b') {
        event.preventDefault()
        setLeftOpen((v) => !v)
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [])

  const reportError = useCallback(
    (error: unknown) => {
      if (error instanceof ApiError && error.status === 401) onLogin()
      else pushToast(errorMessage(error), { tone: 'danger' })
    },
    [onLogin],
  )

  const changeTask = useCallback(
    (id: string) => {
      navigate({ task: id, panel: activePanel, view: panelToView(activePanel) })
    },
    [navigate, activePanel],
  )

  // 会话操作状态
  const [mode, setMode] = useState<ComposeMode>('interrupt-prompt')
  const [pending, setPending] = useState<string | null>(null)
  const [uploading, setUploading] = useState(false)
  const currentAction = useRef<string | null>(null)
  const textareaRef = useRef<HTMLTextAreaElement>(null)
  const lastSubmitted = useRef('')

  const runAction = async (name: string, callback: () => Promise<unknown>) => {
    if (currentAction.current && name !== 'interrupt') return
    if (currentAction.current === 'interrupt') return
    currentAction.current = name
    setPending(name)
    try {
      await callback()
    } catch (error) {
      reportError(error)
    } finally {
      if (currentAction.current === name) {
        currentAction.current = null
        setPending(null)
      }
    }
  }

  const handleRenameSubmit = async () => {
    if (!task || isMasterTask(task)) {
      setRenaming(false)
      return
    }
    const trimmed = renameValue.trim()
    setRenaming(false)
    if (!trimmed || trimmed === task.name) return
    try {
      const response = await write(taskPath(task.id), { name: trimmed }, 'PATCH')
      const updated = response.status === 204 ? await json<Task>(taskPath(task.id)) : ((await response.json()) as Task)
      onUpdate(updated)
      pushToast(`已重命名为「${updated.name}」`, { tone: 'ok' })
    } catch (e) {
      reportError(e)
    }
  }

  const handleConfig = (
    body: Partial<Pick<Task, 'network' | 'engine' | 'budget_usd' | 'token_limit' | 'model_id' | 'thinking_level'>> & {
      resume?: boolean
    },
  ) => {
    if (!task) return
    void runAction('configuration', async () => {
      const response = await write(taskPath(task.id), body, 'PATCH')
      const updated = response.status === 204 ? await json<Task>(taskPath(task.id)) : ((await response.json()) as Task)
      onUpdate(updated)
      const changedLimit = body.resume || body.budget_usd !== undefined || body.token_limit !== undefined
      if (changedLimit && updated.state !== 'PAUSED') {
        feed.setState({ budgetHit: false, spent: updated.spent_usd ?? 0, state: updated.state })
      }
      if (changedLimit && updated.state === 'IDLE' && lastSubmitted.current) {
        updateDraft(task.id, (cur) => cur || lastSubmitted.current)
        textareaRef.current?.focus()
        pushToast('预算已更新，可继续发送任务', { tone: 'ok' })
      } else {
        pushToast('配置已更新', { tone: 'ok', durationMs: 2200 })
      }
    })
  }

  const handleCompact = useCallback(
    (instructions?: string) => {
      if (!task) return
      void runAction('compact', async () => {
        await write(taskPath(task.id, 'compact'), { instructions: instructions?.trim() ?? '' })
        pushToast('上下文压缩已完成', { tone: 'ok' })
      })
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [task?.id],
  )

  const handleSend = () => {
    if (!task) return
    const currentDraft = drafts.get(task.id) ?? ''
    const currentImages = imageDrafts.get(task.id) ?? []
    const text = currentDraft.trim()
    if (!text) {
      textareaRef.current?.focus()
      return
    }
    if (text === '/compact' || text.startsWith('/compact ')) {
      const instructions = text.slice('/compact'.length).trim()
      updateDraft(task.id, (cur) => (cur === currentDraft ? '' : cur))
      handleCompact(instructions)
      return
    }
    const isTaskRunning = liveState === 'RUNNING' || task.state === 'RUNNING'
    const routeName = isTaskRunning ? mode : 'prompt'
    void runAction('message', async () => {
      await write(taskPath(task.id, routeName), { text, attachment_ids: currentImages })
      updateImages(task.id, (prev) => prev.filter((id) => !currentImages.includes(id)))
      lastSubmitted.current = text
      pushSentHistory(task.id, text)
      updateDraft(task.id, (cur) => (cur === currentDraft ? '' : cur))
      requestAnimationFrame(() => {
        const el = textareaRef.current
        if (el) {
          el.style.height = '44px'
          el.focus()
        }
      })
    })
  }

  const handleInterrupt = () => {
    if (!task) return
    const active =
      liveState === 'RUNNING' ||
      liveState === 'QUEUED' ||
      liveState === 'INTERRUPTING' ||
      task.state === 'RUNNING' ||
      task.state === 'QUEUED'
    if (!active) return
    void runAction('interrupt', async () => {
      await write(taskPath(task.id, 'interrupt'))
      pushToast('已停止当前生成', { tone: 'info' })
    })
  }

  const handleAddImages = async (files: File[]) => {
    if (!task || !files.length) return
    setUploading(true)
    try {
      for (const file of files) {
        const data = await json<{ id: string }>(taskPath(task.id, 'attachments'), { method: 'POST', body: file })
        updateImages(task.id, (prev) => [...prev, data.id])
      }
    } catch (e) {
      reportError(e)
    } finally {
      setUploading(false)
    }
  }

  const handleImportSource = async (files: File[]) => {
    if (!task || !files.length) return
    void runAction('import', async () => {
      for (const file of files) {
        const form = new FormData()
        form.append('file', file)
        await request(taskPath(task.id, 'import?overwrite=1'), { method: 'POST', body: form })
      }
      pushToast(`已导入 ${files.length} 个文件到 /workspace/src`, { tone: 'ok' })
    })
  }

  const handleRelease = () => {
    if (!task) return
    void runAction('release', async () => {
      await write(taskPath(task.id, 'release'))
      pushToast('已释放该会话的算力资源', { tone: 'ok' })
    })
  }

  // 对话主舞台全区域拖拽上传（图片作为视觉附件，其他文件导入 /workspace/src）
  const currentModel = useMemo(() => models.find((m) => m.id === task?.model_id), [models, task?.model_id])
  const visionSupported = !!currentModel?.supports_vision && task?.engine === 'pi'

  const handleStageDragEnter = (e: DragEvent<HTMLElement>) => {
    if (!task || !e.dataTransfer.types.includes('Files')) return
    e.preventDefault()
    stageDragDepth.current += 1
    if (!stageDragOver) setStageDragOver(true)
  }

  const handleStageDragOver = (e: DragEvent<HTMLElement>) => {
    if (!task || !e.dataTransfer.types.includes('Files')) return
    e.preventDefault()
  }

  const handleStageDragLeave = (e: DragEvent<HTMLElement>) => {
    if (!task || !e.dataTransfer.types.includes('Files')) return
    e.preventDefault()
    stageDragDepth.current = Math.max(0, stageDragDepth.current - 1)
    if (stageDragDepth.current === 0) setStageDragOver(false)
  }

  const handleStageDrop = (e: DragEvent<HTMLElement>) => {
    if (!task) return
    e.preventDefault()
    stageDragDepth.current = 0
    setStageDragOver(false)
    const dropped = Array.from(e.dataTransfer.files)
    if (!dropped.length) return
    const imageFiles = dropped.filter((f) => f.type.startsWith('image/'))
    const sourceFiles = dropped.filter((f) => !f.type.startsWith('image/'))
    if (imageFiles.length > 0) {
      if (!visionSupported) {
        pushToast(
          task.engine !== 'pi' ? '仅 Pi 引擎支持图片附件' : '当前所选模型不支持视觉图片输入',
          { tone: 'warn' },
        )
      } else {
        void handleAddImages(imageFiles)
      }
    }
    if (sourceFiles.length > 0) {
      void handleImportSource(sourceFiles)
    }
  }

  const railButtons: { id: DrawerPanel; label: string; icon: typeof FolderTree }[] = [
    { id: 'files', label: PANEL_LABELS.files, icon: FolderTree },
    { id: 'terminal', label: '终端与串口', icon: TerminalIcon },
    { id: 'timeline', label: PANEL_LABELS.timeline, icon: GitBranch },
    { id: 'inspector', label: '监控与配置', icon: Activity },
  ]

  const board = task ? index.boards[task.id] : undefined

  return (
    <div className="sbox-shell">
      {/* 顶栏 (42px) */}
      <header className="sbox-topbar">
        <div className="flex min-w-0 items-center gap-2">
          <Tooltip content={leftOpen ? '收起会话栏 (Ctrl+B)' : '展开会话栏 (Ctrl+B)'} placement="bottom">
            <button
              type="button"
              className="sbox-icon-btn"
              aria-label="切换左侧会话栏"
              aria-pressed={leftOpen}
              onClick={() => setLeftOpen((v) => !v)}
            >
              <PanelLeft size={16} />
            </button>
          </Tooltip>

          <div className="flex min-w-0 items-center gap-1.5 text-[13px]">
            <span className="font-semibold tracking-tight text-[var(--text-secondary)]">SBOX</span>
            <span className="text-[var(--text-muted)]">/</span>

            {task ? (
              renaming && !isMasterTask(task) ? (
                <input
                  autoFocus
                  aria-label="重命名会话"
                  value={renameValue}
                  onChange={(e) => setRenameValue(e.target.value)}
                  onBlur={() => void handleRenameSubmit()}
                  onKeyDown={(e) => {
                    if (e.nativeEvent.isComposing || e.keyCode === 229) return
                    if (e.key === 'Enter') void handleRenameSubmit()
                    if (e.key === 'Escape') setRenaming(false)
                  }}
                  maxLength={120}
                  className="sbox-input !h-6.5 !w-52 !px-2 !text-[13px]"
                />
              ) : isMasterTask(task) ? (
                <span className="truncate font-semibold text-[var(--text-primary)]">漏洞复现总控</span>
              ) : (
                <Tooltip content="点击重命名会话" placement="bottom">
                  <button
                    type="button"
                    onClick={() => {
                      setRenameValue(task.name)
                      setRenaming(true)
                    }}
                    className="group inline-flex min-w-0 items-center gap-1.5 rounded-[6px] px-1.5 py-0.5 font-semibold text-[var(--text-primary)] hover:bg-[var(--bg-surface-2)]"
                  >
                    <span className="max-w-[260px] truncate">{task.name}</span>
                    <Pencil size={11} className="shrink-0 text-[var(--text-muted)] opacity-0 group-hover:opacity-100" />
                  </button>
                </Tooltip>
              )
            ) : (
              <span className="text-[var(--text-secondary)]">工作台</span>
            )}

            {task && (
              <Badge
                tone={taskBadgeTone(liveState)}
                dot
                pulse={liveState === 'RUNNING'}
                size="xs"
                className="ml-1"
              >
                {taskStateLabel(liveState)}
              </Badge>
            )}
          </div>
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          <button
            type="button"
            className="sbox-btn !h-7 !px-2.5 !text-[12px]"
            onClick={() => setDialog('commands')}
          >
            <Command size={13} />
            <span className="hidden sm:inline">命令面板</span>
            <kbd className="sbox-kbd">Ctrl+K</kbd>
          </button>

          <Tooltip content={checkpointReason || '创建快照检查点'} placement="bottom">
            <button
              type="button"
              className="sbox-btn !h-7 !px-2.5 !text-[12px]"
              disabled={!!checkpointReason}
              onClick={() => setDialog('snapshot')}
            >
              <Camera size={13} />
              <span className="hidden sm:inline">快照</span>
            </button>
          </Tooltip>

          <Tooltip content={theme === 'dark' ? '切换浅色主题' : '切换深色主题'} placement="bottom">
            <button
              type="button"
              className="sbox-icon-btn"
              aria-label="切换主题"
              onClick={toggleTheme}
            >
              {theme === 'dark' ? <Sun size={15} /> : <Moon size={15} />}
            </button>
          </Tooltip>

          <Tooltip content="退出登录" placement="bottom">
            <button
              type="button"
              className="sbox-icon-btn"
              aria-label="退出登录"
              onClick={() => void write('/logout').then(onLogin, reportError)}
            >
              <LogOut size={15} />
            </button>
          </Tooltip>
        </div>
      </header>

      {/* 主体四区：左栏 + 中央对话舞台 + 右侧可调宽抽屉 + 44px 图标轨 */}
      <div className="sbox-body">
        {leftOpen && (
          <Sidebar
            tasks={tasks}
            task={task}
            unread={index.unread}
            boards={index.boards}
            onTask={changeTask}
            onCreate={() => {
              setCreateError('')
              setDialog('create')
            }}
            onDelete={(item) => setDeleteTarget(item)}
            onOpenSettings={(tab) => {
              setSettingsTab(tab)
              setSettingsOpen(true)
            }}
          />
        )}

        {/* 中央对话主舞台（永远常驻，支持全区域文件拖放上传） */}
        <main
          className="sbox-stage"
          onDragEnter={handleStageDragEnter}
          onDragOver={handleStageDragOver}
          onDragLeave={handleStageDragLeave}
          onDrop={handleStageDrop}
        >
          {stageDragOver && task && (
            <div className="sbox-stage-dropzone">
              <div className="flex flex-col items-center gap-2 rounded-[10px] border border-[var(--border-default)] bg-[var(--bg-elevated)] px-6 py-4 text-center shadow-lg">
                <Upload size={20} className="text-[var(--accent-indigo)]" />
                <div className="text-[13.5px] font-semibold text-[var(--text-primary)]">松开以上传文件</div>
                <div className="text-[12px] text-[var(--text-secondary)]">
                  图片将附加到当前消息，源码与压缩包将导入 <code className="numeric">/workspace/src</code>
                </div>
              </div>
            </div>
          )}

          {task ? (
            <>
              {board && <BoardBanner board={board} />}
              <Session
                key={task.id}
                feed={feed}
                task={task.id}
                taskName={isMasterTask(task) ? '漏洞复现总控' : task.name}
                isMaster={isMasterTask(task)}
                onQuickPrompt={(text) => {
                  updateDraft(task.id, text)
                  textareaRef.current?.focus()
                }}
              />
              <Composer
                task={task}
                feed={feed}
                models={models}
                usdBudgets={usdBudgets}
                draft={drafts.get(task.id) ?? ''}
                images={imageDrafts.get(task.id) ?? []}
                sentHistory={sentHistories.get(task.id) ?? []}
                mode={mode}
                pending={pending}
                uploading={uploading}
                textareaRef={textareaRef}
                onDraftChange={(val) => updateDraft(task.id, val)}
                onModeChange={setMode}
                onSend={handleSend}
                onInterrupt={handleInterrupt}
                onCompact={handleCompact}
                onAddImages={handleAddImages}
                onRemoveImage={(attId) => updateImages(task.id, (prev) => prev.filter((id) => id !== attId))}
                onImportSource={handleImportSource}
                onOpenNodeTerminal={openNodeTerminal}
                onConfig={handleConfig}
              />
            </>
          ) : (
            <div className="flex flex-1 flex-col items-center justify-center gap-2.5 p-6 text-center">
              <h2 className="text-[15px] font-semibold text-[var(--text-primary)]">
                {route.task ? '未找到指定会话' : '暂无活动会话'}
              </h2>
              <p className="text-[12.5px] text-[var(--text-secondary)]">
                {route.task ? '该会话可能已被删除，请选择其他会话或新建一个。' : '创建一个隔离沙箱会话以开始工作。'}
              </p>
              <button
                type="button"
                className="sbox-btn sbox-btn-primary mt-1"
                onClick={() => {
                  setCreateError('')
                  setDialog('create')
                }}
              >
                <Plus size={14} />
                <span>新建会话</span>
              </button>
            </div>
          )}
        </main>

        {/* 右侧可折叠、可拖拽调宽抽屉 */}
        {activePanel && (
          <section
            className="sbox-drawer"
            style={{ width: `${drawerWidth}px` }}
            aria-label={PANEL_LABELS[activePanel]}
          >
            <div
              className={`sbox-drawer-resizer ${draggingDrawer ? 'dragging' : ''}`}
              onMouseDown={startDrawerResize}
              role="separator"
              aria-orientation="vertical"
              aria-label="拖拽调整右侧面板宽度"
            />
            <div className="flex h-10 shrink-0 items-center justify-between border-b border-[var(--border-subtle)] px-3.5 select-none">
              <span className="text-[12.5px] font-semibold text-[var(--text-primary)]">
                {activePanel === 'terminal'
                  ? '终端与串口'
                  : activePanel === 'inspector'
                    ? '监控与配置'
                    : PANEL_LABELS[activePanel]}
              </span>
              <Tooltip content="收起面板" placement="left">
                <button
                  type="button"
                  className="sbox-icon-btn !h-6.5 !w-6.5"
                  aria-label="收起右侧面板"
                  onClick={() => setPanel(null)}
                >
                  <X size={14} />
                </button>
              </Tooltip>
            </div>

            <div className="min-h-0 flex-1 overflow-hidden">
              {activePanel === 'files' &&
                (task ? (
                  <Files
                    task={task.id}
                    version={filesVersion}
                    deliverablesVersion={deliverablesVersion}
                    reportsVersion={reportsVersion}
                  />
                ) : (
                  <div className="p-6 text-center text-[12.5px] text-[var(--text-muted)]">请先选择会话</div>
                ))}

              {activePanel === 'terminal' &&
                (task ? (
                  <Suspense
                    fallback={
                      <div className="flex h-full items-center justify-center text-[12.5px] text-[var(--text-muted)]">
                        正在加载终端组件…
                      </div>
                    }
                  >
                    <Terminal task={task.id} nodes={task.nodes} node={selectedNode} onSelect={selectNode} />
                  </Suspense>
                ) : (
                  <div className="p-6 text-center text-[12.5px] text-[var(--text-muted)]">请先选择会话</div>
                ))}

              {activePanel === 'timeline' &&
                (task ? (
                  <Timeline
                    taskId={task.id}
                    visible
                    snapshots={snapshots}
                    loaded={snapshotsLoaded}
                    feed={feed}
                    error={snapshotError || checkpointError}
                    pending={
                      !!pending ||
                      !!checkpointReason ||
                      liveState === 'RUNNING' ||
                      liveState === 'INTERRUPTING' ||
                      liveState === 'PAUSED'
                    }
                    head={task.snapshot_id}
                    linkedSnapshot={route.snapshot}
                    restore={(snapshot) => setRestoreTarget({ snapshot, fromPicker: false })}
                    navigate={navigate}
                  />
                ) : (
                  <div className="p-6 text-center text-[12.5px] text-[var(--text-muted)]">请先选择会话</div>
                ))}

              {activePanel === 'inspector' && (
                <Inspector
                  task={task}
                  feed={feed}
                  meshIPs={index.mesh_ips}
                  pending={!!pending}
                  checkpointReason={checkpointReason}
                  onConfig={handleConfig}
                  onOpenTerminal={openNodeTerminal}
                  onRelease={handleRelease}
                  onOpenSnapshot={() => setDialog('snapshot')}
                  onOpenRestore={() => setDialog('restore')}
                />
              )}
            </div>
          </section>
        )}

        {/* 最右侧 44px 竖排图标轨 */}
        <aside className="sbox-rail" aria-label="右侧工具栏">
          {railButtons.map((item) => {
            const Icon = item.icon
            const active = activePanel === item.id
            return (
              <Tooltip key={item.id} content={item.label} placement="left">
                <button
                  type="button"
                  aria-label={item.label}
                  aria-pressed={active}
                  onClick={() => togglePanel(item.id)}
                  className={`sbox-rail-btn ${active ? 'active' : ''}`}
                >
                  <Icon size={16} />
                </button>
              </Tooltip>
            )
          })}
        </aside>
      </div>

      {/* 宽版设置中心 (780px) */}
      <SettingsModal
        open={settingsOpen}
        initialTab={settingsTab}
        models={models}
        refresh={refreshModels}
        onClose={() => setSettingsOpen(false)}
      />

      {/* 新建会话弹窗 */}
      <NewTaskModal
        open={dialog === 'create'}
        kernelProfiles={index.kernel_profiles}
        pending={pendingCreate}
        error={createError}
        onClose={() => setDialog(null)}
        onCreate={(options) => {
          if (pendingCreate) return
          setPendingCreate(true)
          setCreateError('')
          void onCreate(options)
            .then(() => setDialog(null))
            .catch((e) => {
              const msg = errorMessage(e)
              setCreateError(msg)
              reportError(e)
            })
            .finally(() => setPendingCreate(false))
        }}
      />

      {/* 创建快照弹窗 */}
      <Modal
        open={dialog === 'snapshot' && !!task}
        onClose={() => setDialog(null)}
        size="sm"
        title="创建快照检查点"
        description="保存当前 L2 沙箱工作区与 Pi 会话状态"
      >
        <form
          className="flex flex-col gap-3"
          onSubmit={(e) => {
            e.preventDefault()
            if (!task) return
            const tag = String(new FormData(e.currentTarget).get('tag') ?? '').trim()
            if (!tag) return
            void runAction('snapshot', async () => {
              await write(taskPath(task.id, 'snapshots'), { tag })
              setDialog(null)
              pushToast(`已创建快照「${tag}」`, { tone: 'ok' })
            })
          }}
        >
          <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
            <span>快照标签</span>
            <input
              name="tag"
              className="sbox-input"
              placeholder="例如：环境搭建完成"
              maxLength={128}
              required
              autoFocus
            />
          </label>
          <div className="flex justify-end gap-2">
            <button type="button" className="sbox-btn" onClick={() => setDialog(null)}>
              取消
            </button>
            <button type="submit" className="sbox-btn sbox-btn-primary" disabled={!!pending}>
              {pending === 'snapshot' ? '保存中…' : '创建快照'}
            </button>
          </div>
        </form>
      </Modal>

      {/* 恢复快照选择弹窗 */}
      <Modal
        open={dialog === 'restore' && !!task}
        onClose={() => setDialog(null)}
        size="md"
        title="选择要恢复的快照"
      >
        <SnapshotPicker
          snapshots={snapshots}
          loaded={snapshotsLoaded}
          error={snapshotError}
          pending={!!pending}
          restore={(snapshot) => setRestoreTarget({ snapshot, fromPicker: true })}
        />
      </Modal>

      {/* 命令面板 (Ctrl+K) */}
      <Modal open={dialog === 'commands'} onClose={() => setDialog(null)} size="md" title="命令面板">
        <AppCommands
          commands={[
            {
              name: '新建复现会话',
              key: 'Ctrl+N',
              run: () => {
                setCreateError('')
                setDialog('create')
              },
            },
            {
              name: leftOpen ? '收起左侧会话栏' : '展开左侧会话栏',
              key: 'Ctrl+B',
              run: () => {
                setLeftOpen((v) => !v)
                setDialog(null)
              },
            },
            ...railButtons.map((btn) => ({
              name: `切换右侧面板：${btn.label}`,
              run: () => {
                togglePanel(btn.id)
                setDialog(null)
              },
            })),
            {
              name: '创建快照检查点',
              disabled: !!checkpointReason,
              run: () => setDialog('snapshot'),
            },
            {
              name: '从快照恢复会话',
              disabled: !!checkpointReason,
              run: () => setDialog('restore'),
            },
            {
              name: '打开模型配置',
              run: () => {
                setSettingsTab('models')
                setSettingsOpen(true)
                setDialog(null)
              },
            },
            {
              name: '打开提示词模板',
              run: () => {
                setSettingsTab('templates')
                setSettingsOpen(true)
                setDialog(null)
              },
            },
            {
              name: '打开系统设置',
              run: () => {
                setSettingsTab('system')
                setSettingsOpen(true)
                setDialog(null)
              },
            },
            {
              name: theme === 'dark' ? '切换为浅色主题' : '切换为深色主题',
              run: () => {
                toggleTheme()
                setDialog(null)
              },
            },
          ]}
        />
      </Modal>

      {/* 删除会话二次确认弹窗 */}
      <ConfirmModal
        open={!!deleteTarget}
        danger
        title="永久删除会话"
        description={`确定删除会话「${deleteTarget?.name ?? ''}」及其全部工作区文件、快照与交付产物吗？此操作无法恢复。`}
        confirmLabel="确认删除"
        onCancel={() => setDeleteTarget(null)}
        onConfirm={async () => {
          if (!deleteTarget) return
          const target = deleteTarget
          try {
            await request(taskPath(target.id), { method: 'DELETE' })
            remove(target.id)
            if (task?.id === target.id) {
              const master = tasks.find((t) => isMasterTask(t))
              changeTask(master?.id ?? 'master')
            }
            pushToast(`已删除会话「${target.name}」`, { tone: 'ok' })
          } catch (e) {
            reportError(e)
          } finally {
            setDeleteTarget(null)
          }
        }}
      />

      {/* 恢复快照二次确认弹窗 */}
      <ConfirmModal
        open={!!restoreTarget && !!task}
        danger
        title="恢复快照检查点"
        description={`确定将当前工作区、会话历史与节点内存恢复到快照「${restoreTarget?.snapshot.tag ?? ''}」吗？当前未保存的变更将被覆盖。`}
        confirmLabel="确认恢复"
        onCancel={() => setRestoreTarget(null)}
        onConfirm={async () => {
          if (!restoreTarget || !task) return
          const { snapshot, fromPicker } = restoreTarget
          setRestoreTarget(null)
          await runAction('restore', async () => {
            await write(taskPath(task.id, `snapshots/${encodeURIComponent(snapshot.id)}/restore`))
            if (fromPicker) setDialog(null)
            pushToast(`已恢复到快照「${snapshot.tag}」`, { tone: 'ok' })
          })
        }}
      />
    </div>
  )
}
