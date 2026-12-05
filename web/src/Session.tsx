import { useVirtualizer } from '@tanstack/react-virtual'
import DOMPurify from 'dompurify'
import {
  AlertTriangle,
  ArrowDown,
  Brain,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Circle,
  Clock,
  Cpu,
  FileText,
  Globe,
  Layers,
  LoaderCircle,
  ShieldAlert,
  Terminal as TerminalIcon,
} from 'lucide-react'
import { Marked, Renderer } from 'marked'
import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useStore } from 'zustand'
import { clock, errorMessage, request, taskPath } from './api'
import { Badge, ImageLightbox, ProgressBar, pushToast } from './components/ui'
import { escapeHtml, highlightCode } from './highlight'
import { boardStepStatusLabel, UI_TEXT } from './i18n'
import { LiveLog } from './LiveLog'
import type { Block, Feed } from './stream'
import type { Board } from './useWorkbench'

const renderer = new Renderer()
renderer.code = (token) => {
  const rawLang = token.lang?.split(/\s/, 1)[0]?.trim() ?? ''
  const langLabel = rawLang || 'text'
  const { html } = highlightCode(token.text, rawLang, 24_576)
  return `<div class="code-block"><div class="code-header"><span class="code-lang">${escapeHtml(langLabel)}</span><button type="button" class="code-copy-btn" data-copy-code="1">复制</button></div><pre><code class="hljs">${html}</code></pre></div>`
}

const markdown = new Marked({ renderer, breaks: false, gfm: true })
const liveMarkdownLimit = 16 * 1024
const safeHtml = (html: string) =>
  DOMPurify.sanitize(html, {
    FORBID_TAGS: ['img', 'video', 'audio', 'iframe', 'form', 'svg', 'math'],
    ADD_ATTR: ['data-copy-code'],
  })

const HtmlPart = memo(function HtmlPart({ html }: { html: string }) {
  return <div className="markdown-part" dangerouslySetInnerHTML={{ __html: html }} />
})

const Markdown = memo(function Markdown({ text, live }: { text: string; live: boolean }) {
  const ref = useRef({ prefix: '', parts: [] as string[], processed: 0 })
  const parsed = useMemo<{ parts: readonly string[]; tail: string; plain?: string; fenced?: boolean }>(() => {
    const cache = ref.current
    if (text.length < cache.processed || !text.startsWith(cache.prefix)) {
      Object.assign(cache, { prefix: '', parts: [], processed: 0 })
    }
    let tail = text.slice(cache.processed)
    if (!live) return { parts: cache.parts, tail: safeHtml(markdown.parse(tail, { async: false })) }
    if (tail.length > 256) {
      const split = tail.lastIndexOf('\n\n', liveMarkdownLimit - 2)
      if (split > 0) {
        const tokens = markdown.lexer(tail.slice(0, split + 2))
        const stable = tokens.slice(0, -2)
        const raw = stable.map((token) => token.raw).join('')
        if (
          raw &&
          tail.startsWith(raw) &&
          !stable.some(
            (token) =>
              token.type === 'code' &&
              /^\s*[`~]{3}/.test(token.raw) &&
              !/[\r\n]\s*[`~]{3,}\s*$/.test(token.raw),
          )
        ) {
          cache.parts.push(safeHtml(markdown.parser(stable)))
          cache.prefix += raw
          cache.processed += raw.length
          tail = text.slice(cache.processed)
        }
      }
    }
    if (tail.length > liveMarkdownLimit) {
      const opening = /^(?:[ \t]*\r?\n)* {0,3}(?:`{3,}|~{3,})[^\r\n]*\r?\n/.exec(tail.slice(0, liveMarkdownLimit))
      return {
        parts: cache.parts,
        tail: '',
        plain: opening ? tail.slice(opening[0].length) : tail,
        fenced: !!opening,
      }
    }
    const tokens = markdown.lexer(tail)
    const last = tokens.at(-1)
    if (last?.type === 'code' && /^\s*[`~]{3}/.test(last.raw) && !/[\r\n]\s*[`~]{3,}\s*$/.test(last.raw)) {
      return {
        parts: cache.parts,
        tail: safeHtml(
          markdown.parser(tokens.slice(0, -1)) +
            `<div class="code-block"><div class="code-header"><span class="code-lang">${escapeHtml(last.lang || 'text')}</span></div><pre><code>${escapeHtml(last.text)}</code></pre></div>`,
        ),
      }
    }
    return { parts: cache.parts, tail: safeHtml(markdown.parser(tokens)) }
  }, [text, live])

  return (
    <div className="markdown">
      {parsed.parts.map((html, index) => (
        <HtmlPart key={index} html={html} />
      ))}
      {parsed.plain === undefined ? (
        <HtmlPart key="tail" html={parsed.tail} />
      ) : (
        <div className="markdown-part">
          {parsed.fenced ? (
            <div className="code-block">
              <pre>
                <code>{parsed.plain}</code>
              </pre>
            </div>
          ) : (
            <div className="markdown-live-text">{parsed.plain}</div>
          )}
        </div>
      )}
    </div>
  )
})

const logPageBytes = 8192
const logWindowLines = 500
const logLineHeight = 20

function LogText({ text, label }: { text: string; label: string }) {
  const [first, setFirst] = useState(0)
  const lines = useMemo(() => {
    const all = text.split('\n')
    return all.length > logWindowLines ? ['…', ...all.slice(1 - logWindowLines)] : all
  }, [text])
  const start = Math.max(0, Math.min(first, lines.length - 1) - 2)
  return (
    <div
      className="log-preview numeric"
      aria-label={label}
      tabIndex={0}
      onScroll={(event) => setFirst(Math.floor(event.currentTarget.scrollTop / logLineHeight))}
    >
      <div className="log-preview-track" style={{ height: lines.length * logLineHeight }}>
        <pre style={{ transform: `translateY(${start * logLineHeight}px)` }}>
          {lines.slice(start, start + 16).join('\n')}
        </pre>
      </div>
    </div>
  )
}

function LogPage({ text }: { text: string }) {
  const lines = useMemo(() => text.split('\n'), [text])
  const parent = useRef<HTMLDivElement>(null)
  const virtual = useVirtualizer({
    count: lines.length,
    getScrollElement: () => parent.current,
    estimateSize: () => logLineHeight,
    overscan: 10,
  })
  const rows = virtual.getVirtualItems()
  return (
    <div
      className="log-page-scroll numeric"
      aria-label="日志字节分片"
      tabIndex={0}
      ref={parent}
      style={{ height: Math.min(500, lines.length) * logLineHeight }}
    >
      <div className="log-page-content" style={{ height: virtual.getTotalSize() }}>
        {rows.map(({ index, start }) => (
          <div className="log-line" key={index} style={{ transform: `translateY(${start}px)` }}>
            {lines[index] || '\u00a0'}
          </div>
        ))}
      </div>
    </div>
  )
}

function ByteLog({ task, exec, truncated }: { task: string; exec: string; truncated?: boolean }) {
  const [open, setOpen] = useState(false)
  const [offset, setOffset] = useState(0)
  const [next, setNext] = useState<number | undefined>()
  const [page, setPage] = useState<string | null>(null)
  const [error, setError] = useState('')
  const [loading, setLoading] = useState(false)
  const [stay, setStay] = useState(false)
  const decoder = useRef(new TextDecoder())
  const currentRead = useRef<AbortController | null>(null)
  useLayoutEffect(() => () => currentRead.current?.abort(), [])

  async function load(start: number) {
    currentRead.current?.abort()
    const abort = new AbortController()
    currentRead.current = abort
    setError('')
    setLoading(true)
    if (start <= offset || start !== next) decoder.current = new TextDecoder()
    try {
      const response = await request(
        taskPath(task, `logs/${encodeURIComponent(exec)}?offset=${start}&limit=${logPageBytes}`),
        { signal: abort.signal },
      )
      const buffer = await response.arrayBuffer()
      if (abort.signal.aborted) return
      const range = response.headers.get('Content-Range')?.match(/^bytes (\d+)-(\d+)\/(\d+|\*)$/)
      const end = range ? Number(range[2]) + 1 : start + buffer.byteLength
      const hasNext = range && range[3] !== '*' ? end < Number(range[3]) : buffer.byteLength === logPageBytes
      if (buffer.byteLength > logPageBytes) throw new Error('日志接口返回超出请求的字节范围')
      setPage(decoder.current.decode(buffer, { stream: hasNext }))
      setOffset(start)
      setNext(hasNext ? end : undefined)
      setStay(true)
    } catch (failure) {
      if (!abort.signal.aborted) setError(errorMessage(failure))
    } finally {
      if (!abort.signal.aborted) setLoading(false)
    }
  }

  return (
    <div className="mt-2 border-t border-[var(--border-subtle)] pt-1.5">
      <div className="flex items-center gap-2 text-[11.5px]">
        <button
          type="button"
          className="inline-flex items-center gap-1 text-[var(--text-secondary)] hover:text-[var(--text-primary)]"
          aria-expanded={open}
          onClick={() => {
            if (!open && !stay && !loading) void load(0)
            setOpen(!open)
          }}
        >
          <FileText size={13} />
          <span>{open ? '收起完整日志' : '查看完整日志'}</span>
        </button>
        {truncated && <span className="text-[var(--text-muted)]">预览输出已截断</span>}
      </div>
      {open && (
        <div className="mt-2 rounded-[6px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)] p-2">
          <div className="mb-1.5 flex items-center justify-between gap-2 text-[11px]">
            <span className="numeric text-[var(--text-secondary)]">字节偏移 {offset.toLocaleString()}</span>
            <div className="flex items-center gap-1.5">
              <button
                type="button"
                className="sbox-btn !h-6 !px-2 !text-[11px]"
                disabled={loading || offset === 0}
                onClick={() => void load(Math.max(0, offset - logPageBytes))}
              >
                上一页
              </button>
              <button
                type="button"
                className="sbox-btn !h-6 !px-2 !text-[11px]"
                disabled={loading || next === undefined}
                onClick={() => {
                  if (next !== undefined) void load(next)
                }}
              >
                下一页
              </button>
            </div>
          </div>
          {loading && (
            <div className="log-feedback">
              <LoaderCircle size={12} className="spin" /> 正在读取日志分片…
            </div>
          )}
          {error && (
            <div className="log-feedback text-[var(--status-danger)]" role="alert">
              {error}
            </div>
          )}
          {page !== null && <LogPage key={offset} text={page} />}
        </div>
      )}
    </div>
  )
}

function ExecStatus({ block }: { block: Block }) {
  const label =
    block.exit === undefined
      ? block.failed
        ? '执行失败'
        : block.live
          ? '运行中'
          : '—'
      : block.exit === 0
        ? '退出码 0'
        : `退出码 ${block.exit}`
  const toneClass =
    block.failed || (block.exit !== undefined && block.exit !== 0)
      ? 'text-[var(--status-danger)]'
      : block.exit === 0
        ? 'text-[var(--status-ok)]'
        : 'text-[var(--text-secondary)]'
  const duration =
    block.elapsed === undefined
      ? '—'
      : block.elapsed >= 1000
        ? `${(block.elapsed / 1000).toFixed(1)}s`
        : `${Math.round(block.elapsed)}ms`

  return (
    <div className="numeric ml-auto flex shrink-0 items-center gap-2 text-[11px] text-[var(--text-muted)]">
      {block.live && <LoaderCircle size={12} className="spin text-[var(--accent-indigo)]" />}
      <span className={toneClass}>{label}</span>
      <span className="border-l border-[var(--border-subtle)] pl-2">{duration}</span>
    </div>
  )
}

function ThinkingElapsed({ startedAt }: { startedAt: string }) {
  const [sec, setSec] = useState(() => {
    const t = Date.parse(startedAt)
    return Number.isFinite(t) ? Math.max(0, Math.floor((Date.now() - t) / 1000)) : 0
  })
  useEffect(() => {
    const t = Date.parse(startedAt)
    const base = Number.isFinite(t) ? t : Date.now()
    const timer = window.setInterval(() => {
      setSec(Math.max(0, Math.floor((Date.now() - base) / 1000)))
    }, 1000)
    return () => window.clearInterval(timer)
  }, [startedAt])
  return <span className="numeric text-[11px] text-[var(--accent-indigo)]">{sec}s</span>
}

const BlockRow = memo(function BlockRow({
  feed,
  id,
  task,
  onPreviewImage,
}: {
  feed: Feed
  id: string
  task: string
  onPreviewImage: (src: string, filename: string) => void
}) {
  const block = useStore(feed, (state) => state.blocks.get(id))
  const [expanded, setExpanded] = useState(false)
  if (!block) return null

  if (block.kind === 'message') {
    const isUser = block.role === 'user'
    if (isUser) {
      return (
        <article className="msg-user-wrap">
          <div className="msg-user-bubble">
            <div className="mb-1 flex items-center justify-end gap-2 text-[11px] text-[var(--text-muted)]">
              <span>{block.label || '我'}</span>
              <time className="numeric" dateTime={block.at}>
                {clock(block.at)}
              </time>
            </div>
            {block.text && <div className="whitespace-pre-wrap text-[13.75px] leading-relaxed">{block.text}</div>}
            {block.attachments && block.attachments.length > 0 && (
              <div className="mt-2 flex flex-wrap justify-end gap-2">
                {block.attachments.map((attId) => {
                  const src = `/api/v1${taskPath(task, `attachments/${attId}`)}`
                  return (
                    <button
                      type="button"
                      key={attId}
                      onClick={() => onPreviewImage(src, `附件-${attId.slice(0, 8)}.png`)}
                      className="group relative overflow-hidden rounded-[6px] border border-[var(--border-default)] bg-[var(--bg-canvas)]"
                      title="点击查看大图"
                    >
                      <img
                        src={src}
                        loading="lazy"
                        alt="消息图片附件"
                        className="h-20 w-20 object-cover transition-transform duration-150 group-hover:scale-105"
                      />
                    </button>
                  )
                })}
              </div>
            )}
          </div>
        </article>
      )
    }

    return (
      <article className="msg-assistant">
        <div className="mb-1.5 flex items-center gap-2 text-[11.5px] text-[var(--text-muted)]">
          <span className="font-medium text-[var(--text-secondary)]">智能体</span>
          <time className="numeric" dateTime={block.at}>
            {clock(block.at)}
          </time>
          {block.live && (
            <span className="inline-flex items-center gap-1 text-[var(--accent-indigo)]">
              <span className="status-dot indigo pulse" />
              <span>生成中</span>
            </span>
          )}
        </div>
        <Markdown text={block.text} live={block.live} />
      </article>
    )
  }

  if (block.kind === 'notice') {
    return (
      <article
        className={`flex items-start gap-2 rounded-[8px] border px-3 py-2 text-[12.5px] ${
          block.failed
            ? 'border-[color-mix(in_srgb,var(--status-danger)_38%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-danger)_8%,transparent)] text-[var(--text-primary)]'
            : 'border-[var(--border-subtle)] bg-[var(--bg-surface-1)] text-[var(--text-secondary)]'
        }`}
      >
        <AlertTriangle
          size={14}
          className={`mt-0.5 shrink-0 ${block.failed ? 'text-[var(--status-danger)]' : 'text-[var(--status-warn)]'}`}
        />
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span className="font-medium">{block.label}</span>
            <time className="numeric text-[11px] text-[var(--text-muted)]" dateTime={block.at}>
              {clock(block.at)}
            </time>
          </div>
          {block.text && <p className="mt-0.5 break-words text-[12px] text-[var(--text-secondary)]">{block.text}</p>}
          {block.serial && (
            <div className="mt-2">
              <div className="mb-1 text-[11px] font-medium text-[var(--status-danger)]">串口诊断输出</div>
              <LogText text={block.serial} label="串口诊断输出" />
            </div>
          )}
        </div>
      </article>
    )
  }

  const isExec = block.kind === 'exec'
  return (
    <article className="compact-block" data-expanded={expanded ? 'true' : 'false'}>
      <button
        type="button"
        className="compact-toggle"
        aria-expanded={expanded}
        onClick={() => setExpanded((v) => !v)}
      >
        <ChevronRight size={13} className={`chevron ${expanded ? 'rotated' : ''}`} />
        {isExec ? (
          <TerminalIcon size={13} className="shrink-0 text-[var(--text-muted)]" />
        ) : (
          <Brain size={13} className="shrink-0 text-[var(--accent-indigo)]" />
        )}
        <span
          className={`min-w-0 truncate ${isExec ? 'numeric text-[12px] text-[var(--text-primary)]' : 'text-[12px]'}`}
          title={isExec ? block.label : undefined}
        >
          {isExec ? block.label : block.live ? '正在思考…' : '思考过程'}
        </span>
        {isExec ? (
          <ExecStatus block={block} />
        ) : (
          <span className="numeric ml-auto flex shrink-0 items-center gap-2 text-[11px] text-[var(--text-muted)]">
            {!expanded && block.text.length > 0 && (
              <span>{block.text.length.toLocaleString()} 字</span>
            )}
            {block.live ? (
              <span className="inline-flex items-center gap-1.5">
                <ThinkingElapsed startedAt={block.at} />
                <LoaderCircle size={12} className="spin text-[var(--accent-indigo)]" />
              </span>
            ) : (
              clock(block.at)
            )}
          </span>
        )}
      </button>
      {expanded &&
        (isExec ? (
          <div className="compact-body">
            {block.live && block.liveLog && block.execId ? (
              <LiveLog
                key={block.execId}
                task={task}
                execution={block.execId}
                enabled={expanded}
                render={(text) => <LogText text={text} label="实时命令输出" />}
              />
            ) : block.text ? (
              <LogText text={block.text} label="命令输出" />
            ) : (
              <div className="text-[12px] text-[var(--text-muted)]">暂无输出</div>
            )}
            {block.serial && (
              <div className="mt-2">
                <div className="mb-1 text-[11px] font-medium text-[var(--status-danger)]">串口诊断输出</div>
                <LogText text={block.serial} label="串口诊断输出" />
              </div>
            )}
            {block.execId && <ByteLog exec={block.execId} task={task} truncated={block.truncated} />}
          </div>
        ) : (
          <div className="thinking-body">
            <Markdown text={block.text} live={block.live} />
          </div>
        ))}
    </article>
  )
})

const QUICK_SCENARIOS = [
  {
    icon: Globe,
    title: 'Web / 应用层 CVE 复现',
    desc: '部署目标服务、定位触发路径并编写最小化 PoC',
    prompt: '请在沙箱环境中搭建目标 Web 应用，定位漏洞触发点并编写最小化 PoC 脚本，验证复现效果后输出交付报告。',
  },
  {
    icon: ShieldAlert,
    title: '用户态 UAF / 内存破坏',
    desc: '结合 ASan 与 GDB 定位释放重用并归档崩溃取证',
    prompt: '请编译目标程序并开启调试符号，使用 GDB 分析 UAF / 内存破坏触发路径，构造稳定复现输入并归档取证日志。',
  },
  {
    icon: Cpu,
    title: 'Linux 内核 / KASAN 调试',
    desc: '在 L3 虚拟机触发漏洞并捕获完整串口 KASAN 栈',
    prompt: '请在 L3 节点编译运行触发程序，捕获串口中的 KASAN / Oops 完整调用栈，分析根因并整理最小复现代码。',
  },
  {
    icon: Layers,
    title: '多机协同漏洞验证',
    desc: '在 lab-mesh 内网拓扑中验证跨节点服务端/客户端漏洞',
    prompt: '请在 lab-mesh 内网环境下分别启动服务端与客户端节点，完成跨主机漏洞触发验证并整理网络交互与日志证据。',
  },
] as const

export function BoardBanner({ board }: { board: Board }) {
  const [expanded, setExpanded] = useState(false)
  const total = board.steps.length
  const done = board.steps.filter((s) => s.status.toLowerCase() === 'done').length

  return (
    <div className="shrink-0 border-b border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/95 backdrop-blur-sm">
      <div className="mx-auto max-w-[840px] px-6 py-2">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="flex w-full items-center gap-2.5 text-left"
          aria-expanded={expanded}
        >
          {expanded ? (
            <ChevronDown size={13} className="shrink-0 text-[var(--text-muted)]" />
          ) : (
            <ChevronRight size={13} className="shrink-0 text-[var(--text-muted)]" />
          )}
          <Badge tone="indigo" size="xs">
            {board.phase || '执行中'}
          </Badge>
          <span className="min-w-0 flex-1 truncate text-[12.5px] font-medium text-[var(--text-primary)]">
            {board.current || '正在推进任务步骤'}
          </span>
          <div className="flex shrink-0 items-center gap-2.5">
            <div className="w-24">
              <ProgressBar value={done} max={Math.max(1, total)} height={3} tone="indigo" label="任务阶段进度" />
            </div>
            <span className="numeric text-[11px] text-[var(--text-secondary)]">
              {done}/{total}
            </span>
          </div>
        </button>

        {expanded && total > 0 && (
          <div className="mt-2.5 grid gap-1.5 border-t border-[var(--border-subtle)] pt-2.5">
            {board.steps.map((step, idx) => {
              const st = step.status.toLowerCase()
              const isDone = st === 'done'
              const isActive = st === 'active' || st === 'in_progress'
              const isBlocked = st === 'blocked'
              return (
                <div key={idx} className="flex items-center gap-2 text-[12px]">
                  {isDone ? (
                    <CheckCircle2 size={13} className="shrink-0 text-[var(--status-ok)]" />
                  ) : isActive ? (
                    <LoaderCircle size={13} className="spin shrink-0 text-[var(--accent-indigo)]" />
                  ) : isBlocked ? (
                    <AlertTriangle size={13} className="shrink-0 text-[var(--status-danger)]" />
                  ) : (
                    <Circle size={13} className="shrink-0 text-[var(--text-muted)]" />
                  )}
                  <span className={`min-w-0 flex-1 truncate ${isDone ? 'text-[var(--text-secondary)] line-through' : 'text-[var(--text-primary)]'}`}>
                    {step.title}
                  </span>
                  <Badge
                    size="xs"
                    tone={isDone ? 'ok' : isActive ? 'indigo' : isBlocked ? 'danger' : 'muted'}
                  >
                    {boardStepStatusLabel(step.status)}
                  </Badge>
                </div>
              )
            })}
          </div>
        )}
      </div>
    </div>
  )
}

export function Session({
  feed,
  task,
  taskName,
  isMaster,
  onQuickPrompt,
}: {
  feed: Feed
  task: string
  taskName: string
  isMaster: boolean
  onQuickPrompt: (text: string) => void
}) {
  const ids = useStore(feed, (state) => state.ids)
  const loadingInitial = useStore(feed, (state) => state.loadingInitial)
  const compacting = useStore(feed, (state) => state.compacting)
  const compactingAuto = useStore(feed, (state) => state.compactingAuto)
  const loadingOlder = useStore(feed, (state) => state.loadingOlder)
  const hasOlder = useStore(feed, (state) => state.hasOlder)
  const loadOlder = useStore(feed, (state) => state.loadOlder)

  const parent = useRef<HTMLDivElement>(null)
  const pinned = useRef(true)
  const position = useRef({ top: 0, height: 0 })
  const pointerAtScrollbar = useRef(false)
  const touchStartY = useRef<number | undefined>(undefined)
  const olderAnchor = useRef<{ scrollHeight: number; scrollTop: number; prevCount: number } | null>(null)
  const lastScrollLoadAt = useRef(0)
  const prevLoadingInitial = useRef(loadingInitial)

  const [showLatest, setShowLatest] = useState(false)
  const [lightbox, setLightbox] = useState<{ src: string; filename: string } | null>(null)

  const updateLatch = useCallback((locked: boolean) => {
    if (pinned.current === locked) return
    pinned.current = locked
    setShowLatest(!locked)
  }, [])

  const scrollBottom = useCallback(() => {
    const element = parent.current
    if (!element) return
    const height = element.scrollHeight
    const top = Math.max(0, height - element.clientHeight)
    if (Math.abs(top - element.scrollTop) > 0.5) element.scrollTop = top
    position.current = { top, height }
  }, [])

  const getKey = useCallback((index: number) => feed.getState().ids[index] ?? index, [feed])
  const virtual = useVirtualizer({
    count: ids.length,
    getScrollElement: () => parent.current,
    getItemKey: getKey,
    estimateSize: () => 56,
    overscan: 5,
    useAnimationFrameWithResizeObserver: true,
  })
  virtual.shouldAdjustScrollPositionOnItemSizeChange = (item, _delta, instance) =>
    !pinned.current && item.start < (instance.scrollOffset ?? 0)
  const total = virtual.getTotalSize()

  // 首屏加载结束时立即滚底
  useLayoutEffect(() => {
    const wasLoading = prevLoadingInitial.current
    prevLoadingInitial.current = loadingInitial
    if (wasLoading && !loadingInitial) {
      pinned.current = true
      setShowLatest(false)
      scrollBottom()
    }
  }, [loadingInitial, scrollBottom])

  // 加载更早历史消息后，零跳动补偿 scrollTop
  useLayoutEffect(() => {
    const anchor = olderAnchor.current
    const element = parent.current
    if (!anchor || !element) return
    if (!loadingOlder) {
      const delta = element.scrollHeight - anchor.scrollHeight
      if (delta > 0) {
        element.scrollTop = anchor.scrollTop + delta
        position.current = { top: element.scrollTop, height: element.scrollHeight }
      }
      olderAnchor.current = null
    }
  }, [ids.length, loadingOlder, total])

  // 处于吸底态时，随着流式输出自动保持滚底
  useLayoutEffect(() => {
    if (pinned.current && !olderAnchor.current) {
      scrollBottom()
    }
  }, [ids.length, scrollBottom, total])

  // 切换任务时重置滚动状态
  useEffect(() => {
    pinned.current = true
    setShowLatest(false)
    olderAnchor.current = null
  }, [task])

  const triggerLoadOlder = useCallback(() => {
    const element = parent.current
    if (!element || !hasOlder || loadingOlder || olderAnchor.current) return
    // 手动或滚动触发加载更早消息时先解除吸底锁，避免加载完毕后瞬间跳回底部
    updateLatch(false)
    olderAnchor.current = {
      scrollHeight: element.scrollHeight,
      scrollTop: element.scrollTop,
      prevCount: ids.length,
    }
    void loadOlder()
  }, [hasOlder, ids.length, loadOlder, loadingOlder, updateLatch])

  const reconcileScroll = () => {
    const element = parent.current
    if (!element) return
    const top = element.scrollTop
    const height = element.scrollHeight
    const previous = position.current
    position.current = { top, height }

    if (top > previous.top && height - element.clientHeight - top <= 28) {
      updateLatch(true)
    } else if (pointerAtScrollbar.current && top < previous.top) {
      updateLatch(false)
    }

    if (!pinned.current && top < 120 && hasOlder && !loadingOlder && performance.now() - lastScrollLoadAt.current > 400) {
      lastScrollLoadAt.current = performance.now()
      triggerLoadOlder()
    }
  }

  const releaseLatch = () => updateLatch(false)

  // 代码块一键复制事件委托（1.5s 已复制 ✓ 状态反馈）
  const handleContainerClick = (event: React.MouseEvent<HTMLDivElement>) => {
    const target = event.target as HTMLElement | null
    const btn = target?.closest<HTMLButtonElement>('[data-copy-code]')
    if (!btn) return
    const codeEl = btn.closest('.code-block')?.querySelector('pre code')
    const content = codeEl?.textContent ?? ''
    if (!content) return
    void navigator.clipboard.writeText(content).then(
      () => {
        const prevTimer = Number(btn.dataset.copyTimer)
        if (prevTimer) window.clearTimeout(prevTimer)
        btn.textContent = '已复制 ✓'
        btn.classList.add('copied')
        const timerId = window.setTimeout(() => {
          if (btn.isConnected) {
            btn.textContent = '复制'
            btn.classList.remove('copied')
            delete btn.dataset.copyTimer
          }
        }, 1500)
        btn.dataset.copyTimer = String(timerId)
      },
      () => {
        pushToast('复制失败，请检查剪贴板权限', { tone: 'danger' })
      },
    )
  }

  return (
    <div className="session-content">
      {compacting && (
        <div className="shrink-0 border-b border-[color-mix(in_srgb,var(--accent-indigo)_35%,var(--border-subtle))] bg-[color-mix(in_srgb,var(--accent-indigo)_10%,var(--bg-surface-1))] px-4 py-1.5 text-center text-[12px] text-[var(--accent-indigo)]">
          <span className="inline-flex items-center gap-2 font-medium">
            <LoaderCircle size={13} className="spin" />
            <span>{compactingAuto ? '上下文接近上限，正在自动压缩历史对话…' : '正在执行 /compact 压缩上下文，请稍候…'}</span>
          </span>
        </div>
      )}
      <div
        className="session-scroll"
        role="region"
        aria-label="会话消息流"
        ref={parent}
        tabIndex={0}
        onClick={handleContainerClick}
        onScroll={reconcileScroll}
        onWheel={(event) => {
          if (event.deltaY < 0) releaseLatch()
        }}
        onKeyDown={(event) => {
          if (event.key === 'ArrowUp' || event.key === 'PageUp' || event.key === 'Home') releaseLatch()
        }}
        onPointerDown={(event) => {
          if (event.clientX >= event.currentTarget.getBoundingClientRect().right - 14) {
            pointerAtScrollbar.current = true
            releaseLatch()
          }
        }}
        onPointerMove={(event) => {
          if (!event.buttons) {
            pointerAtScrollbar.current = event.clientX >= event.currentTarget.getBoundingClientRect().right - 14
          }
        }}
        onPointerLeave={() => {
          pointerAtScrollbar.current = false
        }}
        onTouchStart={(event) => {
          touchStartY.current = event.touches[0]?.clientY
        }}
        onTouchMove={(event) => {
          if (touchStartY.current != null && (event.touches[0]?.clientY ?? touchStartY.current) > touchStartY.current) {
            releaseLatch()
          }
        }}
      >
        <div className="session-inner">
          {loadingInitial && ids.length === 0 ? (
            <div className="flex flex-col items-center justify-center gap-2 py-24 text-[12.5px] text-[var(--text-secondary)]">
              <LoaderCircle size={18} className="spin text-[var(--accent-indigo)]" />
              <span>正在同步最近会话记录…</span>
            </div>
          ) : ids.length > 0 ? (
            <>
              <div className="mb-4 flex items-center justify-center text-[11.5px] text-[var(--text-muted)]">
                {loadingOlder ? (
                  <span className="inline-flex items-center gap-1.5 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-3 py-1">
                    <LoaderCircle size={12} className="spin text-[var(--accent-indigo)]" />
                    <span>加载更早消息…</span>
                  </span>
                ) : hasOlder ? (
                  <button
                    type="button"
                    onClick={triggerLoadOlder}
                    className="inline-flex items-center gap-1.5 rounded-full border border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-3 py-1 text-[var(--text-secondary)] hover:border-[var(--border-default)] hover:text-[var(--text-primary)]"
                  >
                    <Clock size={12} />
                    <span>{UI_TEXT.loadOlder}</span>
                  </button>
                ) : (
                  <span className="text-[11px] text-[var(--text-muted)]">{UI_TEXT.noMoreHistory}</span>
                )}
              </div>

              <div className="event-track" style={{ height: total }}>
                {virtual.getVirtualItems().map((item) => {
                  const id = ids[item.index]
                  return (
                    id && (
                      <div
                        className="event-slot"
                        data-index={item.index}
                        ref={virtual.measureElement}
                        key={item.key}
                        style={{ transform: `translateY(${item.start}px)` }}
                      >
                        <BlockRow
                          feed={feed}
                          id={id}
                          task={task}
                          onPreviewImage={(src, filename) => setLightbox({ src, filename })}
                        />
                      </div>
                    )
                  )
                })}
              </div>
            </>
          ) : (
            <div className="mx-auto flex max-w-[640px] flex-col pt-12 pb-6">
              <div className="flex items-center gap-2.5">
                <span className="flex h-8 w-8 shrink-0 items-center justify-center rounded-[8px] border border-[var(--border-default)] bg-[var(--bg-surface-1)] text-[var(--accent-indigo)]">
                  <TerminalIcon size={16} />
                </span>
                <div className="min-w-0">
                  <h2 className="truncate text-[15px] font-semibold tracking-tight text-[var(--text-primary)]">
                    {isMaster ? '漏洞复现总控' : taskName}
                  </h2>
                  <p className="text-[12px] text-[var(--text-secondary)]">
                    {isMaster
                      ? '描述目标漏洞或研究需求，总控将自动拆解任务、调度沙箱子会话并汇总产物。'
                      : '在下方输入指令，或拖入源码/截图文件直接开始分析。'}
                  </p>
                </div>
              </div>

              <div className="mt-6 grid w-full grid-cols-1 gap-2 sm:grid-cols-2">
                {QUICK_SCENARIOS.map((card) => {
                  const Icon = card.icon
                  return (
                    <button
                      type="button"
                      key={card.title}
                      onClick={() => onQuickPrompt(card.prompt)}
                      className="group flex flex-col gap-1 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-3.5 py-2.5 text-left transition-colors hover:border-[var(--border-strong)] hover:bg-[var(--bg-surface-2)]"
                    >
                      <div className="flex items-center gap-2 text-[12.5px] font-medium text-[var(--text-primary)]">
                        <Icon size={14} className="shrink-0 text-[var(--text-secondary)] group-hover:text-[var(--accent-indigo)]" />
                        <span className="truncate">{card.title}</span>
                      </div>
                      <p className="text-[11.5px] leading-snug text-[var(--text-secondary)]">{card.desc}</p>
                    </button>
                  )
                })}
              </div>

              <div className="mt-5 flex flex-wrap items-center gap-x-4 gap-y-1.5 text-[11.5px] text-[var(--text-muted)]">
                <span className="inline-flex items-center gap-1.5">
                  <kbd className="sbox-kbd">Ctrl+K</kbd> 命令面板
                </span>
                <span className="inline-flex items-center gap-1.5">
                  <kbd className="sbox-kbd">Ctrl+N</kbd> 新建会话
                </span>
                <span className="inline-flex items-center gap-1.5">
                  <kbd className="sbox-kbd">Ctrl+B</kbd> 侧边栏
                </span>
              </div>
            </div>
          )}
        </div>
      </div>

      {showLatest && ids.length > 0 && (
        <button
          type="button"
          className="sbox-popover absolute bottom-3 left-1/2 z-10 inline-flex h-7.5 -translate-x-1/2 items-center gap-1.5 !rounded-full px-3 text-[12px] font-medium text-[var(--text-primary)] hover:border-[var(--border-strong)] hover:bg-[var(--bg-surface-2)]"
          onClick={() => {
            updateLatch(true)
            scrollBottom()
            parent.current?.focus({ preventScroll: true })
          }}
        >
          <ArrowDown size={13} className="text-[var(--accent-indigo)]" />
          <span>回到底部</span>
        </button>
      )}

      <ImageLightbox
        src={lightbox?.src ?? null}
        filename={lightbox?.filename}
        onClose={() => setLightbox(null)}
      />
    </div>
  )
}
