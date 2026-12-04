import {
  AlertTriangle,
  ArrowUp,
  BookOpen,
  FolderUp,
  ImagePlus,
  LoaderCircle,
  Minimize2,
  Network as NetworkIcon,
  Plus,
  Server,
  Sparkles,
  Square,
  X,
} from 'lucide-react'
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { DragEvent, KeyboardEvent, RefObject } from 'react'
import { useStore } from 'zustand'
import {
  engines,
  formatTokens,
  isMasterTask,
  maxTokenLimit,
  maxUsdLimit,
  money,
  networks,
  taskPath,
} from './api'
import type { Engine, Network, Task } from './api'
import {
  ImageLightbox,
  PopoverMenu,
  SelectDropdown,
  Tooltip,
  pushToast,
} from './components/ui'
import type { PopoverMenuItem, SelectOption } from './components/ui'
import {
  connectionLabel,
  engineLabel,
  networkDesc,
  networkLabel,
  thinkingLabel,
} from './i18n'
import { thinkingLevels } from './Models'
import type { Model } from './Models'
import type { Feed } from './stream'
import { usePromptTemplates } from './templates'

export type ComposeMode = 'interrupt-prompt' | 'steer' | 'follow-up'

export type ComposerProps = {
  task: Task
  feed: Feed
  models: readonly Model[]
  usdBudgets: boolean
  draft: string
  images: readonly string[]
  sentHistory?: readonly string[]
  mode: ComposeMode
  pending: string | null
  uploading: boolean
  textareaRef: RefObject<HTMLTextAreaElement | null>
  onDraftChange: (value: string) => void
  onModeChange: (mode: ComposeMode) => void
  onSend: () => void
  onInterrupt: () => void
  onCompact: (instructions?: string) => void
  onAddImages: (files: File[]) => Promise<void>
  onRemoveImage: (id: string) => void
  onImportSource: (files: File[]) => Promise<void>
  onOpenNodeTerminal: (nodeName: string) => void
  onConfig: (
    body: Partial<Pick<Task, 'network' | 'engine' | 'budget_usd' | 'token_limit' | 'model_id' | 'thinking_level'>> & {
      resume?: boolean
    },
  ) => void
}

export function Composer({
  task,
  feed,
  models,
  usdBudgets,
  draft,
  images,
  sentHistory = [],
  mode,
  pending,
  uploading,
  textareaRef,
  onDraftChange,
  onModeChange,
  onSend,
  onInterrupt,
  onCompact,
  onAddImages,
  onRemoveImage,
  onImportSource,
  onOpenNodeTerminal,
  onConfig,
}: ComposerProps) {
  const isMaster = isMasterTask(task)
  const state = useStore(feed, (s) => s.state) ?? task.state
  const spend = useStore(feed, (s) => s.spent)
  const budgetHit = useStore(feed, (s) => s.budgetHit)
  const contextUsed = useStore(feed, (s) => s.contextUsed)
  const compacting = useStore(feed, (s) => s.compacting)
  const compactingAuto = useStore(feed, (s) => s.compactingAuto)
  const connection = useStore(feed, (s) => s.connection)
  const connectionError = useStore(feed, (s) => s.connectionError)

  const templates = usePromptTemplates((s) => s.templates)
  const imageInputRef = useRef<HTMLInputElement>(null)
  const sourceInputRef = useRef<HTMLInputElement>(null)
  const [dragOver, setDragOver] = useState(false)
  const [lightboxSrc, setLightboxSrc] = useState<string | null>(null)
  const [historyCursor, setHistoryCursor] = useState<number | null>(null)

  // 切换任务时重置历史游标
  useEffect(() => {
    setHistoryCursor(null)
  }, [task.id])

  // 稳定自适应高度：发送清空草稿后立即重置回单行高度
  useLayoutEffect(() => {
    const el = textareaRef.current
    if (!el) return
    el.style.height = 'auto'
    const next = Math.min(180, Math.max(44, el.scrollHeight))
    el.style.height = `${next}px`
  }, [draft, textareaRef])

  const enabledModels = useMemo(() => models.filter((m) => m.enabled), [models])
  const currentModel = useMemo(() => models.find((m) => m.id === task.model_id), [models, task.model_id])
  const visionSupported = !!currentModel?.supports_vision && task.engine === 'pi'
  const isRunning = state === 'RUNNING'
  const isBusyState = state === 'RUNNING' || state === 'QUEUED' || state === 'INTERRUPTING'

  // 仅 Worker 计算预算触顶状态；Master 绝不展示预算警告或限额
  const tokenLimit = isMaster ? 0 : (task.token_limit ?? 0)
  const usdLimit = isMaster ? 0 : (task.budget_usd ?? 0)
  const tokensReached = !isMaster && tokenLimit > 0 && (task.used_tokens ?? 0) + (task.estimated_tokens ?? 0) >= tokenLimit
  const costReached = !isMaster && usdLimit > 0 && (spend ?? task.spent_usd ?? 0) >= usdLimit
  const reached = !isMaster && (budgetHit || state === 'PAUSED' || costReached || tokensReached)

  const blocked = !isMaster && state === 'PAUSED' ? task.blocked_reservation : undefined
  const availableTokens = Math.max(
    0,
    tokenLimit - (task.used_tokens ?? 0) - (task.estimated_tokens ?? 0) - (task.reserved_tokens ?? 0),
  )
  const availableUsd = Math.max(0, usdLimit - (spend ?? task.spent_usd ?? 0) - (task.reserved_usd ?? 0))
  const tokenShortfall = blocked ? Math.max(0, blocked.tokens - availableTokens) : 0
  const usdShortfall =
    blocked && usdLimit > 0 ? Math.max(0, Math.ceil(((blocked.usd ?? 0) - availableUsd) * 100 - 1e-8) / 100) : 0
  const resumeFunded = !isMaster && !!blocked && !tokensReached && !costReached && !tokenShortfall && !usdShortfall
  const tokenIncrement = Math.min(tokenShortfall || 100_000, Math.max(0, maxTokenLimit - tokenLimit))
  const usdIncrement = Math.min(usdShortfall || 1, Math.max(0, Math.round((maxUsdLimit - usdLimit) * 100) / 100))
  const canAddTokens = reached && tokenLimit > 0 && tokenIncrement > 0
  const canAddUsd = usdBudgets && reached && usdLimit > 0 && usdIncrement > 0

  const isCompactDraft = useMemo(() => {
    const t = draft.trim()
    return t === '/compact' || t.startsWith('/compact ')
  }, [draft])

  const showSlashMenu = useMemo(() => {
    const t = draft.trimStart()
    return t.startsWith('/') && !t.includes('\n') && '/compact'.startsWith(t.split(/\s/, 1)[0]!.toLowerCase()) && !t.includes(' ')
  }, [draft])

  const sendDisabledReason = useMemo(() => {
    if (uploading) return '正在上传附件，请稍候'
    if (compacting || pending === 'compact') return '正在压缩上下文，请稍候'
    if (isCompactDraft) {
      if (task.engine !== 'pi') return '/compact 仅支持 Pi 引擎'
      if (isBusyState) return '请等待当前回合结束或先停止后再执行 /compact'
      if (pending) return '正在处理当前请求，请稍候'
      return ''
    }
    if (images.length > 0 && !visionSupported) return '当前引擎或模型不支持图片输入，请先移除附件'
    if (reached) return '已触及预算上限，请调整限额或设为无限制'
    if (state === 'QUEUED') return '任务排队中，暂不可发送新消息'
    if (state === 'INTERRUPTING') return '正在停止当前执行，请稍候'
    if (pending) return '正在处理当前请求，请稍候'
    if (!draft.trim()) return '请输入指令内容后发送'
    return ''
  }, [uploading, compacting, pending, isCompactDraft, task.engine, isBusyState, images.length, visionSupported, reached, state, draft])

  const canSend = !sendDisabledReason

  const handleKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    // 严格保护中文输入法选词，避免回车误发送
    if (e.nativeEvent.isComposing || e.keyCode === 229) return

    if (e.key === 'Tab' && showSlashMenu) {
      e.preventDefault()
      onDraftChange('/compact ')
      return
    }

    if (e.key === 'Enter' && !e.shiftKey) {
      e.preventDefault()
      if (canSend) {
        setHistoryCursor(null)
        onSend()
      }
      return
    }

    // 空输入框按 ↑ 快速唤回上一条发送内容；浏览历史时支持 ↑ / ↓ 切换
    if (e.key === 'ArrowUp' && sentHistory.length > 0) {
      const el = e.currentTarget
      const atStart = el.selectionStart === 0 && el.selectionEnd === 0
      if (draft === '' || (historyCursor !== null && atStart)) {
        e.preventDefault()
        const nextIndex = historyCursor === null ? sentHistory.length - 1 : Math.max(0, historyCursor - 1)
        const recalled = sentHistory[nextIndex]
        if (recalled !== undefined) {
          setHistoryCursor(nextIndex)
          onDraftChange(recalled)
        }
      }
      return
    }

    if (e.key === 'ArrowDown' && historyCursor !== null) {
      const el = e.currentTarget
      const atEnd = el.selectionStart === el.value.length && el.selectionEnd === el.value.length
      if (atEnd) {
        e.preventDefault()
        const nextIndex = historyCursor + 1
        if (nextIndex >= sentHistory.length) {
          setHistoryCursor(null)
          onDraftChange('')
        } else {
          setHistoryCursor(nextIndex)
          onDraftChange(sentHistory[nextIndex] ?? '')
        }
      }
    }
  }

  const handleDrop = (e: DragEvent<HTMLDivElement>) => {
    e.preventDefault()
    e.stopPropagation()
    setDragOver(false)
    const allFiles = Array.from(e.dataTransfer.files)
    if (!allFiles.length) return
    const imageFiles = allFiles.filter((f) => f.type.startsWith('image/'))
    const sourceFiles = allFiles.filter((f) => !f.type.startsWith('image/'))

    if (imageFiles.length > 0) {
      if (!visionSupported) {
        pushToast(
          task.engine !== 'pi' ? '仅 Pi 引擎支持图片附件' : '当前所选模型不支持视觉图片输入',
          { tone: 'warn' },
        )
      } else {
        void onAddImages(imageFiles)
      }
    }
    if (sourceFiles.length > 0) {
      void onImportSource(sourceFiles)
    }
  }

  const plusItems = useMemo<PopoverMenuItem[]>(() => {
    const items: PopoverMenuItem[] = [
      {
        id: 'upload-image',
        label: '上传图片附件',
        description: visionSupported ? '支持 PNG / JPEG / WebP，可直接粘贴或拖拽' : undefined,
        icon: <ImagePlus size={14} />,
        disabled: !visionSupported || uploading || !!pending,
        disabledReason:
          task.engine !== 'pi'
            ? '仅 Pi 引擎支持图片输入'
            : '当前模型未开启视觉能力',
        onSelect: () => imageInputRef.current?.click(),
      },
      {
        id: 'import-src',
        label: '导入源码到 /workspace/src',
        description: '支持单个源码文件、多文件或压缩包覆盖上传',
        icon: <FolderUp size={14} />,
        disabled: !!pending,
        onSelect: () => sourceInputRef.current?.click(),
      },
      {
        id: 'compact-context',
        label: '压缩上下文 (/compact)',
        description: '摘要较早对话记录，释放上下文窗口',
        icon: <Minimize2 size={14} />,
        disabled: task.engine !== 'pi' || isBusyState || compacting || !!pending,
        disabledReason:
          task.engine !== 'pi'
            ? '仅 Pi 引擎支持上下文压缩'
            : compacting
              ? '正在压缩上下文…'
              : '请等待当前回合结束或先停止后再压缩',
        onSelect: () => onCompact(),
      },
    ]
    if (templates.length > 0) {
      items.push({ type: 'divider', id: 'div-tpl' })
      for (const tpl of templates) {
        items.push({
          id: `tpl-${tpl.id}`,
          label: `模板：${tpl.name}`,
          description: tpl.category,
          icon: <BookOpen size={14} />,
          onSelect: () => {
            setHistoryCursor(null)
            onDraftChange(draft ? `${draft}\n${tpl.text}` : tpl.text)
            textareaRef.current?.focus()
          },
        })
      }
    }
    return items
  }, [visionSupported, uploading, pending, task.engine, isBusyState, compacting, onCompact, templates, draft, onDraftChange, textareaRef])

  const engineOptions = useMemo<SelectOption<Engine>[]>(
    () =>
      engines.map((e) => ({
        value: e,
        label: engineLabel(e),
        description: e === 'pi' ? '支持思考强度、快照与视觉输入' : 'Claude 原生代理引擎',
      })),
    [],
  )

  const modelOptions = useMemo<SelectOption<string>[]>(
    () =>
      enabledModels.map((m) => ({
        value: m.id,
        label: m.name,
        description: `上下文 ${formatTokens(m.context_window)} · ${m.upstream_model}`,
        badges: [
          ...(m.supports_vision ? [{ label: '视觉', tone: 'ok' as const }] : []),
          ...(m.supports_thinking ? [{ label: '思考', tone: 'indigo' as const }] : []),
        ],
        keywords: [m.id, m.upstream_model, m.api_type],
      })),
    [enabledModels],
  )

  const thinkingOptions = useMemo<SelectOption<string>[]>(
    () =>
      thinkingLevels.map((lvl) => ({
        value: lvl,
        label: thinkingLabel(lvl),
      })),
    [],
  )

  const networkOptions = useMemo<SelectOption<Network>[]>(
    () =>
      networks.map((net) => ({
        value: net,
        label: networkLabel(net),
        description: networkDesc(net),
      })),
    [],
  )

  const contextRatio =
    currentModel && contextUsed !== undefined && currentModel.context_window > 0
      ? Math.min(100, Math.round((contextUsed / currentModel.context_window) * 100))
      : null

  const lockReason = isBusyState ? '任务运行中暂不可更改此配置' : pending ? '正在应用配置，请稍候' : undefined

  return (
    <div className="composer-dock">
      <div
        className={`composer-card ${dragOver ? 'drag-over' : ''}`}
        onDragOver={(e) => {
          e.preventDefault()
          if (!dragOver) setDragOver(true)
        }}
        onDragLeave={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDragOver(false)
        }}
        onDrop={handleDrop}
      >
        {/* 上层上下文条：节点胶囊 + 上下文窗口用量 + 预算提示（仅 Worker）+ 待发图片 */}
        {(task.nodes.length > 0 || currentModel || images.length > 0 || reached || compacting) && (
          <div className="flex flex-col gap-2 border-b border-[var(--border-subtle)] px-3 py-2">
            {/* Worker 专属预算触顶琥珀色提示条 */}
            {reached && !isMaster && (
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-[6px] border border-[color-mix(in_srgb,var(--status-warn)_40%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-warn)_10%,transparent)] px-2.5 py-1.5 text-[12px]">
                <div className="flex items-center gap-1.5 text-[var(--text-primary)]">
                  <AlertTriangle size={14} className="shrink-0 text-[var(--status-warn)]" />
                  <span>当前任务已触及预算上限，提升限额或解除限制后可继续执行。</span>
                </div>
                <div className="flex flex-wrap items-center gap-1.5">
                  {resumeFunded && (
                    <button
                      type="button"
                      className="sbox-btn !h-6 !px-2 !text-[11.5px]"
                      disabled={!!pending}
                      onClick={() => onConfig({ resume: true })}
                    >
                      恢复执行
                    </button>
                  )}
                  {canAddTokens && (
                    <button
                      type="button"
                      className="sbox-btn numeric !h-6 !px-2 !text-[11.5px]"
                      disabled={!!pending}
                      onClick={() => onConfig({ token_limit: tokenLimit + tokenIncrement })}
                    >
                      +{formatTokens(tokenIncrement)}
                    </button>
                  )}
                  <button
                    type="button"
                    className="sbox-btn !h-6 !px-2 !text-[11.5px]"
                    disabled={!!pending}
                    onClick={() => onConfig({ token_limit: 0, ...(usdLimit > 0 ? { budget_usd: 0 } : {}) })}
                  >
                    设为无限制
                  </button>
                  {canAddUsd && (
                    <button
                      type="button"
                      className="sbox-btn numeric !h-6 !px-2 !text-[11.5px]"
                      disabled={!!pending}
                      onClick={() => onConfig({ budget_usd: Math.round((usdLimit + usdIncrement) * 100) / 100 })}
                    >
                      +{money(usdIncrement)}
                    </button>
                  )}
                </div>
              </div>
            )}

            {/* 节点胶囊与上下文用量 */}
            <div className="flex flex-wrap items-center gap-1.5">
              {task.nodes.map((n) => {
                const ok = /^(READY|RUNNING|ACTIVE|ONLINE)$/i.test(n.state)
                const bad = /^(FAILED|CRASHED|STOPPED|OFFLINE)$/i.test(n.state)
                return (
                  <Tooltip key={n.name} content={`打开 ${n.name} 节点终端 (${n.level})`}>
                    <button
                      type="button"
                      onClick={() => onOpenNodeTerminal(n.name)}
                      className="inline-flex h-6 items-center gap-1.5 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-surface-2)] px-2.5 text-[11.5px] text-[var(--text-secondary)] hover:border-[var(--border-strong)] hover:text-[var(--text-primary)]"
                    >
                      <span className={`status-dot ${ok ? 'ok' : bad ? 'danger' : 'warn'}`} />
                      <Server size={11} />
                      <span className="max-w-[140px] truncate font-medium text-[var(--text-primary)]">{n.name}</span>
                      <span className="numeric text-[10px] text-[var(--text-muted)]">{n.level}</span>
                    </button>
                  </Tooltip>
                )
              })}

              {(compacting || pending === 'compact') && (
                <span className="inline-flex h-6 items-center gap-1.5 rounded-full border border-[color-mix(in_srgb,var(--accent-indigo)_45%,var(--border-default))] bg-[color-mix(in_srgb,var(--accent-indigo)_12%,transparent)] px-2.5 text-[11.5px] font-medium text-[var(--accent-indigo)]">
                  <LoaderCircle size={12} className="spin" />
                  <span>{compactingAuto ? '正在自动压缩上下文…' : '正在压缩上下文…'}</span>
                </span>
              )}

              {currentModel && (
                <div className="ml-auto flex items-center gap-1.5">
                  <Tooltip content="最近一轮上下文输入（含缓存）与模型窗口上限">
                    <span className="numeric inline-flex h-6 items-center gap-1.5 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-surface-2)] px-2.5 text-[11px] text-[var(--text-secondary)]">
                      <span>上下文</span>
                      <span className="text-[var(--text-primary)]">
                        {contextUsed !== undefined ? formatTokens(contextUsed) : '0'} / {formatTokens(currentModel.context_window)}
                      </span>
                      {contextRatio !== null && <span className="text-[var(--text-muted)]">({contextRatio}%)</span>}
                    </span>
                  </Tooltip>
                  {task.engine === 'pi' && !isBusyState && !compacting && (
                    <Tooltip content="压缩上下文 (/compact)">
                      <button
                        type="button"
                        disabled={!!pending}
                        onClick={() => onCompact()}
                        className="inline-flex h-6 items-center gap-1 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-surface-2)] px-2 text-[11px] text-[var(--text-secondary)] hover:border-[var(--border-strong)] hover:text-[var(--text-primary)] disabled:opacity-40"
                      >
                        <Minimize2 size={11} />
                        <span>压缩</span>
                      </button>
                    </Tooltip>
                  )}
                </div>
              )}
            </div>

            {/* 待发送图片缩略图条 */}
            {images.length > 0 && (
              <div className="flex flex-wrap items-center gap-2 pt-0.5">
                {images.map((attId) => {
                  const src = `/api/v1${taskPath(task.id, `attachments/${attId}`)}`
                  return (
                    <div
                      key={attId}
                      className="relative h-14 w-14 overflow-visible rounded-[6px] border border-[var(--border-default)] bg-[var(--bg-canvas)]"
                    >
                      <button
                        type="button"
                        onClick={() => setLightboxSrc(src)}
                        className="h-full w-full overflow-hidden rounded-[6px]"
                        title="点击放大预览"
                      >
                        <img src={src} alt="待发送图片" className="h-full w-full object-cover" />
                      </button>
                      <button
                        type="button"
                        aria-label="移除图片"
                        title="移除图片"
                        onClick={() => onRemoveImage(attId)}
                        className="absolute -right-1.5 -top-1.5 flex h-4.5 w-4.5 items-center justify-center rounded-full border border-[var(--border-default)] bg-[var(--bg-elevated)] text-[var(--text-primary)] shadow-sm hover:border-[var(--status-danger)] hover:bg-[var(--status-danger)] hover:text-white"
                      >
                        <X size={10} />
                      </button>
                    </div>
                  )
                })}
                {uploading && (
                  <span className="inline-flex items-center gap-1 text-[11.5px] text-[var(--text-secondary)]">
                    <LoaderCircle size={13} className="spin" /> 正在上传…
                  </span>
                )}
              </div>
            )}
          </div>
        )}

        {/* 斜杠指令提示栏 */}
        {showSlashMenu && (
          <div className="border-b border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/80 px-3 py-1.5">
            <button
              type="button"
              onClick={() => {
                if (task.engine === 'pi' && !isBusyState && !compacting && !pending) {
                  onDraftChange('')
                  onCompact()
                } else {
                  onDraftChange('/compact ')
                  textareaRef.current?.focus()
                }
              }}
              className="flex w-full items-center justify-between gap-2 rounded-[6px] px-2 py-1 text-left text-[12px] hover:bg-[var(--bg-surface-3)]"
            >
              <span className="flex items-center gap-2">
                <Minimize2 size={13} className="text-[var(--accent-indigo)]" />
                <code className="numeric font-semibold text-[var(--text-primary)]">/compact</code>
                <span className="text-[var(--text-secondary)]">压缩当前会话上下文（可附带保留重点说明）</span>
              </span>
              <span className="text-[11px] text-[var(--text-muted)]">Tab 补全 · Enter 执行</span>
            </button>
          </div>
        )}

        {/* 中层自适应输入框 */}
        <textarea
          ref={textareaRef}
          className="composer-textarea"
          rows={1}
          aria-label="输入给智能体的消息"
          placeholder={
            isRunning
              ? mode === 'interrupt-prompt'
                ? '输入新指令，立即中止当前生成并马上执行…'
                : mode === 'steer'
                  ? '输入插话指令，在当前步骤结束后立刻转向引导…'
                  : '输入追问消息，将在当前回合结束后自动执行…'
              : '输入复现指令、/compact 压缩上下文，或拖入图片/源码文件…'
          }
          value={draft}
          onChange={(e) => {
            setHistoryCursor(null)
            onDraftChange(e.target.value)
          }}
          onKeyDown={handleKeyDown}
          onPaste={(e) => {
            const files = Array.from(e.clipboardData.files).filter((f) => f.type.startsWith('image/'))
            if (!files.length) return
            e.preventDefault()
            if (!visionSupported) {
              pushToast(
                task.engine !== 'pi' ? '仅 Pi 引擎支持图片附件' : '当前所选模型不支持视觉图片输入',
                { tone: 'warn' },
              )
              return
            }
            void onAddImages(files)
          }}
        />

        {/* 隐藏文件选择器 */}
        <input
          ref={imageInputRef}
          type="file"
          multiple
          accept="image/png,image/jpeg,image/webp"
          className="hidden"
          onChange={(e) => {
            const files = Array.from(e.target.files ?? [])
            e.target.value = ''
            if (files.length) void onAddImages(files)
          }}
        />
        <input
          ref={sourceInputRef}
          type="file"
          multiple
          className="hidden"
          onChange={(e) => {
            const files = Array.from(e.target.files ?? [])
            e.target.value = ''
            if (files.length) void onImportSource(files)
          }}
        />

        {/* 下层内嵌控件栏 */}
        <div className="flex flex-wrap items-center justify-between gap-2 px-2.5 pb-2.5 pt-1">
          <div className="flex flex-wrap items-center gap-1.5">
            <PopoverMenu
              placement="top"
              align="left"
              ariaLabel="附加内容与模板菜单"
              items={plusItems}
              trigger={
                <span className="sbox-icon-btn !h-7 !w-7 border border-[var(--border-subtle)] bg-[var(--bg-surface-2)]">
                  <Plus size={14} />
                </span>
              }
            />

            <Tooltip content={lockReason} disabled={!lockReason}>
              <SelectDropdown
                value={task.engine}
                options={engineOptions}
                onChange={(engine) => onConfig({ engine })}
                disabled={!!pending || isBusyState}
                placement="top"
                ariaLabel="选择执行引擎"
                triggerClassName="!h-7 !px-2 !text-[12px] !bg-[var(--bg-surface-2)]"
                menuClassName="!w-56"
              />
            </Tooltip>

            <Tooltip content={lockReason} disabled={!lockReason}>
              <SelectDropdown
                value={task.model_id ?? ''}
                options={modelOptions}
                onChange={(model_id) => onConfig({ model_id })}
                disabled={!!pending || isBusyState}
                searchable
                searchPlaceholder="搜索模型名称或标识…"
                placeholder="选择模型"
                placement="top"
                ariaLabel="选择任务模型"
                triggerClassName="!h-7 !max-w-[196px] !px-2 !text-[12px] !bg-[var(--bg-surface-2)]"
                menuClassName="!w-80"
              />
            </Tooltip>

            {currentModel?.supports_thinking && task.engine === 'pi' && (
              <SelectDropdown
                value={task.thinking_level ?? currentModel.default_thinking ?? 'off'}
                options={thinkingOptions}
                onChange={(thinking_level) => onConfig({ thinking_level })}
                disabled={!!pending}
                placement="top"
                ariaLabel="思考强度"
                triggerClassName="!h-7 !px-2 !text-[12px] !bg-[var(--bg-surface-2)] rounded-[6px] border border-[var(--border-default)] hover:border-[var(--border-strong)]"
                menuClassName="!w-36"
                renderTrigger={(sel) => (
                  <span className="inline-flex items-center gap-1 text-[var(--text-primary)]">
                    <Sparkles size={12} className="text-[var(--accent-indigo)]" />
                    <span>思考：{sel?.label ?? '默认'}</span>
                  </span>
                )}
              />
            )}

            {!isMaster && (
              <Tooltip content={lockReason} disabled={!lockReason}>
                <SelectDropdown
                  value={task.network}
                  options={networkOptions}
                  onChange={(network) => onConfig({ network })}
                  disabled={!!pending || isBusyState}
                  placement="top"
                  ariaLabel="网络策略"
                  triggerClassName="!h-7 !px-2 !text-[12px] !bg-[var(--bg-surface-2)] rounded-[6px] border border-[var(--border-default)] hover:border-[var(--border-strong)]"
                  menuClassName="!w-64"
                  renderTrigger={(sel) => (
                    <span className="inline-flex items-center gap-1 text-[var(--text-primary)]">
                      <NetworkIcon size={12} className="text-[var(--text-muted)]" />
                      <span className="max-w-[96px] truncate">{sel?.label ?? networkLabel(task.network)}</span>
                    </span>
                  )}
                />
              </Tooltip>
            )}
          </div>

          <div className="flex items-center gap-2">
            {isRunning && (
              <div className="sbox-segments" role="group" aria-label="运行中消息投递模式">
                <Tooltip content="立即中止当前思考/输出，并马上发送新指令">
                  <button
                    type="button"
                    aria-pressed={mode === 'interrupt-prompt'}
                    onClick={() => onModeChange('interrupt-prompt')}
                  >
                    打断发送
                  </button>
                </Tooltip>
                <Tooltip content="不中断当前步骤，在下一步开始前立即注入引导">
                  <button
                    type="button"
                    aria-pressed={mode === 'steer'}
                    onClick={() => onModeChange('steer')}
                  >
                    插话引导
                  </button>
                </Tooltip>
                <Tooltip content="等待当前完整回合结束后自动发送">
                  <button
                    type="button"
                    aria-pressed={mode === 'follow-up'}
                    onClick={() => onModeChange('follow-up')}
                  >
                    排队追问
                  </button>
                </Tooltip>
              </div>
            )}

            {!isRunning && (
              <span className="hidden select-none text-[11px] text-[var(--text-muted)] md:inline">
                Enter 发送 · Shift+Enter 换行
              </span>
            )}

            <Tooltip
              content={
                connectionError
                  ? `${connectionLabel(connection)}：${connectionError}`
                  : connectionLabel(connection)
              }
            >
              <span className="inline-flex h-7 items-center px-1" aria-label={connectionLabel(connection)}>
                <span
                  className={`status-dot ${
                    connection === 'live'
                      ? 'ok'
                      : connection === 'unauthorized'
                        ? 'danger'
                        : 'warn pulse'
                  }`}
                />
              </span>
            </Tooltip>

            {(isRunning || state === 'QUEUED' || state === 'INTERRUPTING') && (
              <Tooltip content={pending === 'interrupt' || state === 'INTERRUPTING' ? '正在发送停止信号…' : '停止当前生成'}>
                <button
                  type="button"
                  onClick={onInterrupt}
                  disabled={pending === 'interrupt' || state === 'INTERRUPTING'}
                  className="sbox-btn sbox-btn-danger !h-7 !px-2.5 !text-[12px]"
                  aria-label="停止生成"
                >
                  <Square size={10} className="fill-current" />
                  <span>{pending === 'interrupt' || state === 'INTERRUPTING' ? '正在停止…' : '停止'}</span>
                </button>
              </Tooltip>
            )}

            <Tooltip content={canSend ? '发送消息 (Enter)' : sendDisabledReason}>
              <button
                type="button"
                onClick={() => {
                  setHistoryCursor(null)
                  onSend()
                }}
                disabled={!canSend}
                aria-label="发送消息"
                className="inline-flex h-7 w-7 items-center justify-center rounded-[6px] bg-[var(--accent-indigo)] text-white hover:bg-[var(--accent-indigo-hover)] disabled:opacity-40"
              >
                {pending === 'message' ? <LoaderCircle size={14} className="spin" /> : <ArrowUp size={15} />}
              </button>
            </Tooltip>
          </div>
        </div>
      </div>

      <ImageLightbox src={lightboxSrc} filename="待发送附件预览" onClose={() => setLightboxSrc(null)} />
    </div>
  )
}
