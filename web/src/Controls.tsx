import {
  BookOpen,
  ChevronDown,
  ChevronRight,
  Command,
  Cpu,
  Plus,
  Search,
  Shield,
  Sliders,
  Trash2,
  X,
} from 'lucide-react'
import { createContext, useContext, useMemo, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import {
  defaultTokenLimit,
  engines,
  isMasterTask,
  levels,
  maxTokenLimit,
  maxUsdLimit,
  networks,
} from './api'
import type { Engine, Level, Network, Task } from './api'
import { Modal, ProgressBar, SelectDropdown, Tooltip } from './components/ui'
import type { SelectOption } from './components/ui'
import { engineLabel, networkDesc, networkLabel, taskStateLabel, thinkingLabel } from './i18n'
import { Models, thinkingLevels } from './Models'
import type { SettingsTab } from './Models'
import type { Board } from './useWorkbench'

export const DollarBudgets = createContext(false)

export function statusDotClass(state: string): string {
  const s = state.toUpperCase()
  if (s === 'RUNNING') return 'ok pulse'
  if (s === 'QUEUED' || s === 'INTERRUPTING' || s === 'PAUSED') return 'warn'
  if (s === 'FAILED') return 'danger'
  return 'muted'
}

export function Sidebar({
  tasks,
  task,
  unread,
  boards,
  onTask,
  onCreate,
  onDelete,
  onOpenSettings,
}: {
  tasks: readonly Task[]
  task?: Task
  unread: number
  boards: Record<string, Board>
  onTask: (id: string) => void
  onCreate: () => void
  onDelete: (item: Task) => void
  onOpenSettings: (tab: SettingsTab) => void
}) {
  const [query, setQuery] = useState('')
  const [openGroups, setOpenGroups] = useState({ running: true, waiting: true, idle: true })

  const masterTask = useMemo(() => tasks.find((t) => isMasterTask(t)), [tasks])
  const workers = useMemo(() => {
    const q = query.trim().toLowerCase()
    return tasks.filter((t) => {
      if (isMasterTask(t)) return false
      if (!q) return true
      return t.name.toLowerCase().includes(q) || t.id.toLowerCase().includes(q)
    })
  }, [tasks, query])

  const grouped = useMemo(() => {
    const running: Task[] = []
    const waiting: Task[] = []
    const idle: Task[] = []
    for (const item of workers) {
      if (item.state === 'RUNNING' || item.state === 'INTERRUPTING') running.push(item)
      else if (item.state === 'QUEUED' || item.state === 'PAUSED') waiting.push(item)
      else idle.push(item)
    }
    return { running, waiting, idle }
  }, [workers])

  const toggleGroup = (key: keyof typeof openGroups) =>
    setOpenGroups((prev) => ({ ...prev, [key]: !prev[key] }))

  const renderGroup = (key: keyof typeof openGroups, title: string, items: readonly Task[]) => {
    const isOpen = openGroups[key]
    return (
      <div className="mb-2">
        <button
          type="button"
          onClick={() => toggleGroup(key)}
          aria-expanded={isOpen}
          className="flex w-full items-center gap-1.5 rounded-[6px] px-2 py-1 text-[11px] font-semibold tracking-wide text-[var(--text-muted)] hover:text-[var(--text-secondary)]"
        >
          {isOpen ? <ChevronDown size={12} /> : <ChevronRight size={12} />}
          <span>{title}</span>
          <span className="numeric ml-auto text-[10.5px]">{items.length}</span>
        </button>

        {isOpen && items.length > 0 && (
          <div className="mt-0.5 flex flex-col gap-0.5">
            {items.map((item) => {
              const selected = task?.id === item.id
              const board = boards[item.id]
              const doneSteps = board ? board.steps.filter((s) => s.status.toLowerCase() === 'done').length : 0
              const totalSteps = board ? Math.max(1, board.steps.length) : 1
              return (
                <div
                  key={item.id}
                  className={`group relative flex items-center rounded-[6px] border transition-colors ${
                    selected
                      ? 'border-[var(--border-default)] bg-[var(--bg-surface-3)]'
                      : 'border-transparent hover:bg-[var(--bg-surface-2)]'
                  }`}
                >
                  {selected && (
                    <span className="absolute left-0 top-1.5 bottom-1.5 w-[2.5px] rounded-r bg-[var(--accent-indigo)]" />
                  )}
                  <button
                    type="button"
                    onClick={() => onTask(item.id)}
                    aria-pressed={selected}
                    className="flex min-w-0 flex-1 flex-col gap-1 px-2.5 py-1.5 text-left"
                  >
                    <div className="flex items-center gap-2">
                      <span className={`status-dot ${statusDotClass(item.state)}`} title={taskStateLabel(item.state)} />
                      <span
                        className={`truncate text-[12.5px] ${
                          selected ? 'font-medium text-[var(--text-primary)]' : 'text-[var(--text-primary)]'
                        }`}
                        title={item.name}
                      >
                        {item.name}
                      </span>
                    </div>
                    {board && (
                      <div className="flex flex-col gap-1 pl-3.5">
                        <span className="truncate text-[10.5px] text-[var(--text-muted)]" title={board.current}>
                          {board.phase || board.current}
                        </span>
                        <ProgressBar value={doneSteps} max={totalSteps} height={2} tone="indigo" label={`${item.name} 进度`} />
                      </div>
                    )}
                  </button>

                  {!isMasterTask(item) && (
                    <Tooltip content="删除会话">
                      <button
                        type="button"
                        aria-label={`删除 ${item.name}`}
                        onClick={(e) => {
                          e.stopPropagation()
                          onDelete(item)
                        }}
                        className="sbox-icon-btn mr-1 !h-6 !w-6 opacity-0 transition-opacity hover:!text-[var(--status-danger)] group-hover:opacity-100 focus-visible:opacity-100"
                      >
                        <Trash2 size={12} />
                      </button>
                    </Tooltip>
                  )}
                </div>
              )
            })}
          </div>
        )}
      </div>
    )
  }

  return (
    <nav className="sbox-sidebar" aria-label="会话导航栏">
      {/* 顶部新建与搜索 */}
      <div className="flex shrink-0 flex-col gap-2 border-b border-[var(--border-subtle)] p-2.5">
        <button
          type="button"
          onClick={onCreate}
          className="sbox-btn sbox-btn-primary w-full justify-between !px-3"
        >
          <span className="inline-flex items-center gap-1.5">
            <Plus size={14} />
            <span>新建会话</span>
          </span>
          <kbd className="rounded bg-white/15 px-1.5 py-0.5 font-mono text-[10px] text-white/90">Ctrl+N</kbd>
        </button>

        <div className="relative flex items-center">
          <Search size={13} className="pointer-events-none absolute left-2.5 text-[var(--text-muted)]" />
          <input
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="过滤会话名称…"
            aria-label="搜索会话"
            className="sbox-input !h-7.5 !pl-8 !pr-2.5 !text-[12px]"
          />
        </div>
      </div>

      {/* 置顶漏洞复现总控 */}
      {masterTask && (
        <div className="shrink-0 border-b border-[var(--border-subtle)] p-2">
          <button
            type="button"
            onClick={() => onTask(masterTask.id)}
            aria-pressed={task?.id === masterTask.id}
            className={`relative flex w-full items-center justify-between gap-2 rounded-[6px] border px-2.5 py-2 text-left transition-colors ${
              task?.id === masterTask.id
                ? 'border-[color-mix(in_srgb,var(--accent-indigo)_40%,var(--border-default))] bg-[var(--accent-indigo-soft)]'
                : 'border-transparent hover:bg-[var(--bg-surface-2)]'
            }`}
          >
            <div className="flex min-w-0 items-center gap-2">
              <Shield size={14} className="shrink-0 text-[var(--accent-indigo)]" />
              <div className="min-w-0">
                <div className="truncate text-[12.5px] font-semibold text-[var(--text-primary)]">漏洞复现总控</div>
                <div className="text-[10.5px] text-[var(--text-muted)]">{taskStateLabel(masterTask.state)}</div>
              </div>
            </div>
            <div className="flex shrink-0 items-center gap-1.5">
              {unread > 0 && (
                <span
                  aria-label={`${unread} 条未读汇报`}
                  className="numeric inline-flex h-4.5 min-w-4.5 items-center justify-center rounded-full bg-[var(--status-danger)] px-1 text-[10px] font-semibold text-white"
                >
                  {unread > 99 ? '99+' : unread}
                </span>
              )}
              <span className={`status-dot ${statusDotClass(masterTask.state)}`} />
            </div>
          </button>
        </div>
      )}

      {/* 分组会话列表 */}
      <div className="min-h-0 flex-1 overflow-y-auto px-2 py-2">
        {renderGroup('running', '进行中', grouped.running)}
        {renderGroup('waiting', '等待中', grouped.waiting)}
        {renderGroup('idle', '空闲与已结束', grouped.idle)}
        {workers.length === 0 && (
          <div className="px-3 py-6 text-center text-[12px] text-[var(--text-muted)]">
            {query ? '没有匹配的会话' : '暂无子会话'}
          </div>
        )}
      </div>

      {/* 底部固定 3 个设置中心入口 */}
      <div className="shrink-0 border-t border-[var(--border-subtle)] p-2">
        <div className="grid grid-cols-1 gap-0.5">
          <button
            type="button"
            onClick={() => onOpenSettings('models')}
            className="flex items-center gap-2 rounded-[6px] px-2.5 py-1.5 text-[12px] text-[var(--text-secondary)] hover:bg-[var(--bg-surface-2)] hover:text-[var(--text-primary)]"
          >
            <Cpu size={13} />
            <span>模型配置</span>
          </button>
          <button
            type="button"
            onClick={() => onOpenSettings('templates')}
            className="flex items-center gap-2 rounded-[6px] px-2.5 py-1.5 text-[12px] text-[var(--text-secondary)] hover:bg-[var(--bg-surface-2)] hover:text-[var(--text-primary)]"
          >
            <BookOpen size={13} />
            <span>提示词模板</span>
          </button>
          <button
            type="button"
            onClick={() => onOpenSettings('system')}
            className="flex items-center gap-2 rounded-[6px] px-2.5 py-1.5 text-[12px] text-[var(--text-secondary)] hover:bg-[var(--bg-surface-2)] hover:text-[var(--text-primary)]"
          >
            <Sliders size={13} />
            <span>系统设置</span>
          </button>
        </div>
      </div>
    </nav>
  )
}

export type CreateTask = {
  model_id?: string
  thinking_level?: string
  name: string
  nodes: { name: string; level: Level; kernel_profile?: string; source_read_only: boolean }[]
  engine: Engine
  network: Network
  token_limit: number
  budget_usd?: number
}

const TOKEN_PRESETS = [
  { label: '无限制 (0)', value: 0 },
  { label: '200K', value: 200_000 },
  { label: '1M', value: 1_000_000 },
  { label: '5M', value: 5_000_000 },
] as const

export function NewTaskModal({
  open,
  kernelProfiles,
  pending,
  error,
  onClose,
  onCreate,
}: {
  open: boolean
  kernelProfiles: readonly string[]
  pending: boolean
  error?: string
  onClose: () => void
  onCreate: (options: CreateTask) => void
}) {
  const usdBudgets = useContext(DollarBudgets)
  const profiles = useContext(Models).filter((p) => p.enabled)

  const [name, setName] = useState('')
  const [engine, setEngine] = useState<Engine>('pi')
  const [network, setNetwork] = useState<Network>('pull-only')
  const [modelID, setModelID] = useState<string>(() => profiles.find((p) => p.is_worker_default)?.id ?? '')
  const [thinking, setThinking] = useState<string>('off')
  const [tokenLimit, setTokenLimit] = useState<number>(defaultTokenLimit)
  const [budgetUsd, setBudgetUsd] = useState<string>('')
  const [nodes, setNodes] = useState<
    { key: number; name: string; level: Level; readOnly: boolean; kernelProfile: string }[]
  >([{ key: 0, name: 'worker-a', level: 'L2', readOnly: false, kernelProfile: '' }])
  const nodeKey = useRef(1)
  const [warning, setWarning] = useState('')

  const selectedModel = profiles.find((p) => p.id === modelID)

  const engineOptions = useMemo<SelectOption<Engine>[]>(
    () => engines.map((e) => ({ value: e, label: engineLabel(e) })),
    [],
  )
  const networkOptions = useMemo<SelectOption<Network>[]>(
    () => networks.map((n) => ({ value: n, label: networkLabel(n), description: networkDesc(n) })),
    [],
  )
  const modelOptions = useMemo<SelectOption<string>[]>(
    () => [
      { value: '', label: '使用默认子会话模型' },
      ...profiles.map((p) => ({
        value: p.id,
        label: p.name,
        description: p.upstream_model,
        badges: [
          ...(p.supports_vision ? [{ label: '视觉', tone: 'ok' as const }] : []),
          ...(p.supports_thinking ? [{ label: '思考', tone: 'indigo' as const }] : []),
        ],
      })),
    ],
    [profiles],
  )
  const thinkingOptions = useMemo<SelectOption<string>[]>(
    () => thinkingLevels.map((t) => ({ value: t, label: thinkingLabel(t) })),
    [],
  )
  const levelOptions = useMemo<SelectOption<Level>[]>(
    () =>
      levels.map((lvl) => ({
        value: lvl,
        label: lvl,
        description: lvl === 'L1' ? '轻量隔离容器' : lvl === 'L2' ? '标准沙箱（支持快照）' : 'L3 独立内核虚拟机',
      })),
    [],
  )
  const kernelOptions = useMemo<SelectOption<string>[]>(
    () => [
      { value: '', label: '宿主机默认内核' },
      ...kernelProfiles.map((k) => ({ value: k, label: k })),
    ],
    [kernelProfiles],
  )

  return (
    <Modal
      open={open}
      onClose={onClose}
      size="lg"
      title="新建复现会话"
      description="配置隔离沙箱节点拓扑、执行引擎与预算策略"
    >
      <form
        className="flex flex-col gap-3.5"
        onSubmit={(e) => {
          e.preventDefault()
          const trimmed = name.trim()
          if (!trimmed) {
            setWarning('请输入会话名称')
            return
          }
          const requested = nodes.map((n) => ({
            name: n.name.trim(),
            level: n.level,
            source_read_only: n.readOnly,
            ...(n.level === 'L3' && n.kernelProfile ? { kernel_profile: n.kernelProfile } : {}),
          }))
          if (new Set(requested.map((n) => n.name)).size !== requested.length) {
            setWarning('每个计算节点必须使用唯一的名称')
            return
          }
          setWarning('')
          const usdVal = Number(budgetUsd)
          onCreate({
            name: trimmed,
            engine,
            network,
            model_id: modelID,
            thinking_level: selectedModel?.supports_thinking ? thinking : '',
            token_limit: Math.max(0, Math.min(maxTokenLimit, Math.round(tokenLimit))),
            ...(usdBudgets && budgetUsd.trim() && Number.isFinite(usdVal) && usdVal > 0
              ? { budget_usd: usdVal }
              : {}),
            nodes: requested,
          })
        }}
      >
        <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
          <span>会话名称</span>
          <input
            className="sbox-input"
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="例如：CVE-2024-xxxx 复现分析"
            maxLength={120}
            autoFocus
            required
          />
        </label>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
            <span>执行引擎</span>
            <SelectDropdown value={engine} options={engineOptions} onChange={setEngine} fullWidth ariaLabel="选择执行引擎" />
          </div>
          <div className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
            <span>网络策略</span>
            <SelectDropdown value={network} options={networkOptions} onChange={setNetwork} fullWidth ariaLabel="选择网络策略" />
          </div>
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <div className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
            <span>模型选择</span>
            <SelectDropdown
              value={modelID}
              options={modelOptions}
              onChange={(val) => {
                setModelID(val)
                const found = profiles.find((p) => p.id === val)
                setThinking(found?.default_thinking ?? 'off')
              }}
              fullWidth
              searchable
              searchPlaceholder="搜索模型…"
              ariaLabel="选择模型"
            />
          </div>
          {selectedModel?.supports_thinking && engine === 'pi' && (
            <div className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>思考强度</span>
              <SelectDropdown
                value={thinking}
                options={thinkingOptions}
                onChange={setThinking}
                fullWidth
                ariaLabel="选择思考强度"
              />
            </div>
          )}
        </div>

        {/* 预算档位（含无限制 0） */}
        <div className="flex flex-col gap-1.5 text-[12px] text-[var(--text-secondary)]">
          <span>Token 预算上限（0 表示无限制）</span>
          <div className="flex flex-wrap items-center gap-1.5">
            {TOKEN_PRESETS.map((preset) => (
              <button
                key={preset.label}
                type="button"
                onClick={() => setTokenLimit(preset.value)}
                className={`h-7 rounded-[6px] border px-2.5 text-[11.5px] font-medium ${
                  tokenLimit === preset.value
                    ? 'border-[var(--accent-indigo)] bg-[var(--accent-indigo-soft)] text-[var(--badge-indigo-text)]'
                    : 'border-[var(--border-default)] bg-[var(--bg-surface-2)] text-[var(--text-secondary)] hover:border-[var(--border-strong)] hover:text-[var(--text-primary)]'
                }`}
              >
                {preset.label}
              </button>
            ))}
            <input
              type="number"
              min="0"
              max={maxTokenLimit}
              step="1000"
              aria-label="自定义 Token 上限"
              className="sbox-input numeric !h-7 !w-36 !text-[12px]"
              value={tokenLimit}
              onChange={(e) => setTokenLimit(Math.max(0, Number(e.target.value) || 0))}
            />
          </div>
        </div>

        {usdBudgets && (
          <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
            <span>可选美元上限（USD）</span>
            <input
              className="sbox-input numeric"
              type="number"
              min="0.01"
              max={maxUsdLimit}
              step="0.01"
              placeholder="留空表示不限制美元支出"
              value={budgetUsd}
              onChange={(e) => setBudgetUsd(e.target.value)}
            />
          </label>
        )}

        {/* 计算节点列表 */}
        <div className="flex flex-col gap-2">
          <div className="flex items-center justify-between">
            <span className="text-[12px] font-medium text-[var(--text-secondary)]">计算节点拓扑</span>
            <button
              type="button"
              className="sbox-btn !h-7 !text-[11.5px]"
              onClick={() => {
                const key = nodeKey.current++
                setNodes((prev) => [
                  ...prev,
                  { key, name: `worker-${key + 1}`, level: 'L2', readOnly: false, kernelProfile: '' },
                ])
              }}
            >
              <Plus size={12} />
              <span>添加节点</span>
            </button>
          </div>

          <div className="flex flex-col gap-2">
            {nodes.map((item, idx) => (
              <div
                key={item.key}
                className="flex flex-col gap-2 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-2.5"
              >
                <div className="flex items-center gap-2">
                  <input
                    className="sbox-input numeric flex-1"
                    aria-label={`节点 ${idx + 1} 名称`}
                    value={item.name}
                    onChange={(e) =>
                      setNodes((prev) =>
                        prev.map((n) => (n.key === item.key ? { ...n, name: e.target.value } : n)),
                      )
                    }
                    maxLength={64}
                    pattern="[A-Za-z0-9][A-Za-z0-9_\-]*"
                    required
                  />
                  <div className="w-28 shrink-0">
                    <SelectDropdown
                      value={item.level}
                      options={levelOptions}
                      onChange={(lvl) =>
                        setNodes((prev) => prev.map((n) => (n.key === item.key ? { ...n, level: lvl } : n)))
                      }
                      fullWidth
                      ariaLabel={`节点 ${idx + 1} 隔离级别`}
                    />
                  </div>
                  <label className="inline-flex shrink-0 cursor-pointer items-center gap-1.5 text-[11.5px] text-[var(--text-secondary)]">
                    <input
                      type="checkbox"
                      checked={item.readOnly}
                      onChange={(e) =>
                        setNodes((prev) =>
                          prev.map((n) => (n.key === item.key ? { ...n, readOnly: e.target.checked } : n)),
                        )
                      }
                      className="accent-[var(--accent-indigo)]"
                    />
                    <span>源码只读</span>
                  </label>
                  <button
                    type="button"
                    className="sbox-icon-btn !h-7 !w-7"
                    aria-label={`移除节点 ${idx + 1}`}
                    disabled={nodes.length === 1}
                    onClick={() => setNodes((prev) => prev.filter((n) => n.key !== item.key))}
                  >
                    <X size={14} />
                  </button>
                </div>

                {/* L3 内核配置独占整行，不挤占布局 */}
                {item.level === 'L3' && (
                  <div className="flex flex-col gap-1 border-t border-[var(--border-subtle)] pt-2 text-[11.5px] text-[var(--text-secondary)]">
                    <span>L3 内核配置（kernel_profile）</span>
                    <SelectDropdown
                      value={item.kernelProfile}
                      options={kernelOptions}
                      onChange={(val) =>
                        setNodes((prev) =>
                          prev.map((n) => (n.key === item.key ? { ...n, kernelProfile: val } : n)),
                        )
                      }
                      fullWidth
                      ariaLabel={`节点 ${idx + 1} 内核配置`}
                    />
                  </div>
                )}
              </div>
            ))}
          </div>
        </div>

        {(warning || error) && (
          <div
            className="rounded-[6px] border border-[color-mix(in_srgb,var(--status-danger)_40%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-danger)_10%,transparent)] px-3 py-2 text-[12px] text-[var(--status-danger)]"
            role="alert"
          >
            {warning || error}
          </div>
        )}

        <div className="flex items-center justify-end gap-2 pt-1">
          <button type="button" className="sbox-btn" onClick={onClose} disabled={pending}>
            取消
          </button>
          <button type="submit" className="sbox-btn sbox-btn-primary" disabled={pending}>
            <Plus size={14} />
            <span>{pending ? '创建中…' : '创建会话'}</span>
          </button>
        </div>
      </form>
    </Modal>
  )
}

export function Shortcut({ children }: { children: ReactNode }) {
  return <kbd className="sbox-kbd">{children}</kbd>
}

export function AppCommands({
  commands,
}: {
  commands: { name: string; key?: string; run: () => void; disabled?: boolean }[]
}) {
  const [search, setSearch] = useState('')
  const list = commands.filter(({ name }) => name.toLowerCase().includes(search.trim().toLowerCase()))
  const results = useRef<HTMLDivElement>(null)

  return (
    <div className="flex flex-col gap-2.5">
      <div className="relative flex items-center">
        <Command size={14} className="pointer-events-none absolute left-3 text-[var(--text-muted)]" />
        <input
          autoFocus
          placeholder="搜索命令或操作…"
          aria-label="搜索命令"
          value={search}
          onChange={(event) => setSearch(event.target.value)}
          onKeyDown={(event) => {
            if (event.nativeEvent.isComposing || event.keyCode === 229) return
            if (event.key === 'ArrowDown') {
              event.preventDefault()
              results.current?.querySelector<HTMLButtonElement>('button:not(:disabled)')?.focus()
            }
            if (event.key === 'Enter') list.find(({ disabled }) => !disabled)?.run()
          }}
          className="sbox-input !h-9 !pl-9"
        />
      </div>

      <div className="flex max-h-72 flex-col gap-0.5 overflow-y-auto" ref={results}>
        {list.map(({ name, key, run, disabled }) => (
          <button
            key={name}
            type="button"
            disabled={disabled}
            onClick={run}
            onKeyDown={(event) => {
              if (event.key !== 'ArrowUp' && event.key !== 'ArrowDown') return
              event.preventDefault()
              const options = [...(results.current?.querySelectorAll<HTMLButtonElement>('button:not(:disabled)') ?? [])]
              const selected = options.indexOf(event.currentTarget)
              options[selected + (event.key === 'ArrowUp' ? -1 : 1)]?.focus()
            }}
            className="flex items-center justify-between rounded-[6px] px-3 py-2 text-left text-[12.5px] text-[var(--text-primary)] hover:bg-[var(--bg-surface-2)] focus:bg-[var(--bg-surface-3)] focus:outline-none"
          >
            <span className="truncate">{name}</span>
            {key && <Shortcut>{key}</Shortcut>}
          </button>
        ))}
        {!list.length && <div className="py-6 text-center text-[12.5px] text-[var(--text-muted)]">没有匹配的命令</div>}
      </div>
    </div>
  )
}
