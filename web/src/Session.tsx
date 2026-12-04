import { useVirtualizer } from '@tanstack/react-virtual'
import DOMPurify from 'dompurify'
import highlight from 'highlight.js/lib/core'
import bash from 'highlight.js/lib/languages/bash'
import go from 'highlight.js/lib/languages/go'
import jsonLanguage from 'highlight.js/lib/languages/json'
import python from 'highlight.js/lib/languages/python'
import typescript from 'highlight.js/lib/languages/typescript'
import { ArrowDown, ChevronRight, FileText, LoaderCircle, Terminal as TerminalIcon } from 'lucide-react'
import { Marked, Renderer } from 'marked'
import { memo, useCallback, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useStore } from 'zustand'
import { clock, errorMessage, request, taskPath } from './api'
import { LiveLog } from './LiveLog'
import type { Block, Feed } from './stream'

for (const [name, grammar] of Object.entries({ bash, go, json: jsonLanguage, python, typescript })) highlight.registerLanguage(name, grammar)
highlight.registerAliases(['sh', 'shell'], { languageName: 'bash' })
highlight.registerAliases(['ts', 'javascript', 'js'], { languageName: 'typescript' })
const renderer = new Renderer()
const renderCode = renderer.code.bind(renderer)
renderer.code = (token) => {
  const name = token.lang?.split(/\s/, 1)[0] ?? ''
  if (!highlight.getLanguage(name) || token.text.length > 16_384) return renderCode(token)
  return `<pre><code class="hljs">${highlight.highlight(token.text, { language: name }).value}</code></pre>`
}
const markdown = new Marked({ renderer })
const liveMarkdownLimit = 16 * 1024
const safeHtml = (html: string) => DOMPurify.sanitize(html, { FORBID_TAGS: ['img', 'video', 'audio', 'iframe', 'form', 'svg', 'math'] })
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
        if (raw && tail.startsWith(raw) && !stable.some((token) => token.type === 'code' && /^\s*[`~]{3}/.test(token.raw) && !/[\r\n]\s*[`~]{3,}\s*$/.test(token.raw))) {
          cache.parts.push(safeHtml(markdown.parser(stable)))
          cache.prefix += raw
          cache.processed += raw.length
          tail = text.slice(cache.processed)
        }
      }
    }
    // An unfinished paragraph or fence can span a whole reply. Keep showing
    // its text without re-tokenizing and sanitizing the growing block on each frame.
    if (tail.length > liveMarkdownLimit) {
      const opening = /^(?:[ \t]*\r?\n)* {0,3}(?:`{3,}|~{3,})[^\r\n]*\r?\n/.exec(tail.slice(0, liveMarkdownLimit))
      return { parts: cache.parts, tail: '', plain: opening ? tail.slice(opening[0].length) : tail, fenced: !!opening }
    }
    // A live fenced code block stays plain until its closing fence arrives.
    const tokens = markdown.lexer(tail)
    const last = tokens.at(-1)
    if (last?.type === 'code' && /^\s*[`~]{3}/.test(last.raw) && !/[\r\n]\s*[`~]{3,}\s*$/.test(last.raw)) {
      const plain = last.text.replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('>', '&gt;')
      return { parts: cache.parts, tail: safeHtml(markdown.parser(tokens.slice(0, -1)) + `<pre><code>${plain}</code></pre>`) }
    }
    return { parts: cache.parts, tail: safeHtml(markdown.parser(tokens)) }
  }, [text, live])
  return <div className="markdown">
    {parsed.parts.map((html, index) => <HtmlPart key={index} html={html} />)}
    {parsed.plain === undefined ? <HtmlPart key="tail" html={parsed.tail} /> : <div className="markdown-part">
      {parsed.fenced ? <pre><code>{parsed.plain}</code></pre> : <div className="markdown-live-text">{parsed.plain}</div>}
    </div>}
  </div>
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
  // The scroller owns the full line range. Only shape glyphs for visible
  // rows plus overscan when the producer replaces its live preview.
  const start = Math.max(0, Math.min(first, lines.length - 1) - 2)
  return <div className="log-preview numeric" aria-label={label} tabIndex={0}
    onScroll={(event) => setFirst(Math.floor(event.currentTarget.scrollTop / logLineHeight))}>
    <div className="log-preview-track" style={{ height: lines.length * logLineHeight }}>
      <pre style={{ transform: `translateY(${start * logLineHeight}px)` }}>
        {lines.slice(start, start + 16).join('\n')}
      </pre>
    </div>
  </div>
}

function LogPage({ text }: { text: string }) {
  const lines = useMemo(() => text.split('\n'), [text])
  const parent = useRef<HTMLDivElement>(null)
  const virtual = useVirtualizer({ count: lines.length, getScrollElement: () => parent.current, estimateSize: () => logLineHeight, overscan: 10 })
  const rows = virtual.getVirtualItems()
  return <div className="log-page-scroll numeric" aria-label="Log byte slice" tabIndex={0} ref={parent} style={{ height: Math.min(500, lines.length) * logLineHeight }}>
    <div className="log-page-content" style={{ height: virtual.getTotalSize() }}>
      {rows.map(({ index, start }) => <div className="log-line" key={index} style={{ transform: `translateY(${start}px)` }}>{lines[index] || '\u00a0'}</div>)}
    </div>
  </div>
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
      const response = await request(taskPath(task, `logs/${encodeURIComponent(exec)}?offset=${start}&limit=${logPageBytes}`), { signal: abort.signal })
      const buffer = await response.arrayBuffer()
      if (abort.signal.aborted) return
      const range = response.headers.get('Content-Range')?.match(/^bytes (\d+)-(\d+)\/(\d+|\*)$/)
      const end = range ? Number(range[2]) + 1 : start + buffer.byteLength
      const hasNext = range && range[3] !== '*' ? end < Number(range[3]) : buffer.byteLength === logPageBytes
      if (buffer.byteLength > logPageBytes) throw new Error('The log endpoint exceeded the requested byte range.')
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
  return <>
    <div className="log-actions"><button className="text-button" aria-expanded={open} onClick={() => {
      if (!open && !stay && !loading) void load(0)
      setOpen(!open)
    }}><FileText size={14} /> Full log</button>{truncated && <span className="muted">Output truncated</span>}</div>
    <div className={`disclosure ${open ? 'open' : ''}`} inert={!open}><div className="disclosure-inner log-page">
      <div className="byte-controls"><span className="numeric">Byte {offset.toLocaleString()}</span><button className="button" disabled={loading || offset === 0} onClick={() => void load(Math.max(0, offset - logPageBytes))}>Previous</button><button className="button" disabled={loading || next === undefined} onClick={() => { if (next !== undefined) void load(next) }}>Next</button></div>
      {loading && <div className="log-feedback"><LoaderCircle size={13} className="spin" /> Loading log bytes</div>}
      {error && <div className="log-feedback form-error" role="alert">{error}</div>}
      {page !== null && <LogPage key={offset} text={page} />}
    </div></div>
  </>
}

const BlockRow = memo(function BlockRow({ feed, id, task, visible }: { feed: Feed; id: string; task: string; visible: boolean }) {
  const displayed = useRef<Block | undefined>(undefined)
  const block = useStore(feed, (state) => visible ? state.blocks.get(id) : displayed.current)
  useLayoutEffect(() => { if (visible) displayed.current = block }, [visible, block])
  const [expanded, setExpanded] = useState(false)
  const [bodyMounted, mountBody] = useState(false)
  if (!block) return null
  if (block.kind === 'message') return <article className="message-block">
    <div className="message-meta"><span>{block.label}</span><time className="numeric" dateTime={block.at}>{clock(block.at)}</time>{block.live && <span className="stream-cursor" title="Streaming" />}</div>
    <Markdown text={block.text} live={block.live} />
    {block.attachments&&<div className="attachment-strip">{block.attachments.map(id=><img key={id} loading="lazy" src={'/api/v1'+taskPath(task,'attachments/'+id)} alt="Message attachment"/>)}</div>}
  </article>
  if (block.kind === 'notice') return <article className="notice-block"><time className="numeric" dateTime={block.at}>{clock(block.at)}</time><span>{block.label}</span>{block.text && <span>{block.text}</span>}</article>
  const exec = block.kind === 'exec'
  return <article className={exec ? 'exec-block' : 'thinking-block'}>
    <button className="block-toggle" aria-expanded={expanded} aria-controls={`content-${id}`} onClick={() => {
      if (!expanded) mountBody(true)
      setExpanded(!expanded)
    }}>
      <ChevronRight className={expanded ? 'rotated' : ''} size={15} /><span className={exec ? 'exec-command numeric' : 'thinking-label'}>{block.label}</span>
      {exec && <ExecStatus block={block} />}
    </button>
    <div id={`content-${id}`} className={`disclosure ${expanded ? 'open' : ''}`} inert={!expanded} onTransitionEnd={(event) => {
      if (event.target === event.currentTarget && event.propertyName === 'grid-template-rows' && !expanded) mountBody(false)
    }}><div className="disclosure-inner">
      {bodyMounted && (exec ? <div className="exec-content">
        {block.live && block.liveLog && block.execId
          ? <LiveLog key={block.execId} task={task} execution={block.execId} enabled={expanded && visible}
            render={(text) => <LogText text={text} label="Live command output" />} />
          : block.text && <LogText text={block.text} label="Command output" />}
        {block.serial && <><div className="serial-label">Serial diagnostics</div><LogText text={block.serial} label="Serial diagnostics" /></>}
        {block.execId && <ByteLog exec={block.execId} task={task} truncated={block.truncated} />}
      </div> : <div className="thinking-content"><Markdown text={block.text} live={block.live} /></div>)}
    </div></div>
  </article>
})

function ExecStatus({ block }: { block: Block }) {
  const exit = block.exit === undefined ? block.failed ? 'failed' : block.live ? 'running' : '—' : `exit ${block.exit}`
  const tone = block.failed || (block.exit !== undefined && block.exit !== 0) ? 'text-danger' : block.exit === 0 ? 'text-ok' : undefined
  return <div className="exec-metrics numeric"><span className={tone}>{exit}</span><span>{block.elapsed === undefined ? '—' : block.elapsed >= 1000 ? `${(block.elapsed / 1000).toFixed(1)}s` : `${Math.round(block.elapsed)}ms`}</span></div>
}

export function Session({ feed, task, visible }: { feed: Feed; task: string; visible: boolean }) {
  const displayedIds = useRef(feed.getState().ids)
  const ids = useStore(feed, (state) => visible ? state.ids : displayedIds.current)
  useLayoutEffect(() => { if (visible) displayedIds.current = ids }, [ids, visible])
  const parent = useRef<HTMLDivElement>(null)
  const pinned = useRef(true)
  const position = useRef({ top: 0, height: 0 })
  const pointerAtScrollbar = useRef(false)
  const touchStartY = useRef<number | undefined>(undefined)
  const [showLatest, setShowLatest] = useState(false)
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
  // Feed IDs only append, so the virtualizer can retain measured history as the tail grows.
  const getKey = useCallback((index: number) => feed.getState().ids[index] ?? index, [feed])
  const virtual = useVirtualizer({
    count: ids.length,
    getScrollElement: () => parent.current,
    getItemKey: getKey,
    estimateSize: () => 48,
    overscan: 10,
    useAnimationFrameWithResizeObserver: true,
  })
  virtual.shouldAdjustScrollPositionOnItemSizeChange = (item, _delta, instance) => !pinned.current && item.start < (instance.scrollOffset ?? 0)
  const total = virtual.getTotalSize()
  useLayoutEffect(() => { if (visible && pinned.current) scrollBottom() }, [ids.length, scrollBottom, total, visible])
  const reconcileScroll = () => {
    const element = parent.current
    if (!element || !visible) return
    const top = element.scrollTop
    const height = element.scrollHeight
    const previous = position.current
    position.current = { top, height }
    // A queued notification at the previous offset can follow an upward key or wheel event.
    if (top > previous.top && height - element.clientHeight - top <= 24) updateLatch(true)
    else if (pointerAtScrollbar.current && top < previous.top) updateLatch(false)
  }
  const releaseLatch = () => updateLatch(false)
  return <div className="session-content">
    <div className="session-scroll" role="region" aria-label="Session events" ref={parent} tabIndex={0}
      onScroll={reconcileScroll}
      onWheel={(event) => { if (event.deltaY < 0) releaseLatch() }}
      onKeyDown={(event) => { if (event.key === 'ArrowUp' || event.key === 'PageUp' || event.key === 'Home') releaseLatch() }}
      onPointerDown={(event) => {
        if (event.clientX >= event.currentTarget.getBoundingClientRect().right - 12) {
          pointerAtScrollbar.current = true
          releaseLatch()
        }
      }}
      onPointerMove={(event) => { if (!event.buttons) pointerAtScrollbar.current = event.clientX >= event.currentTarget.getBoundingClientRect().right - 12 }}
      onPointerLeave={() => { pointerAtScrollbar.current = false }}
      onTouchStart={(event) => { touchStartY.current = event.touches[0]?.clientY }}
      onTouchMove={(event) => { if (touchStartY.current != null && (event.touches[0]?.clientY ?? touchStartY.current) > touchStartY.current) releaseLatch() }}>
      {ids.length ? <div className="event-track" style={{ height: total }}>
        {virtual.getVirtualItems().map((item) => {
          const id = ids[item.index]
          return id && <div className="event-slot" data-index={item.index} ref={virtual.measureElement} key={item.key} style={{ transform: `translateY(${item.start}px)` }}><BlockRow feed={feed} id={id} task={task} visible={visible} /></div>
        })}
      </div> : <div className="empty-state"><TerminalIcon size={25} /><h2>Session ready</h2><p>Send a prompt to start.</p></div>}
    </div>
    {showLatest && ids.length > 0 && <button className="button latest" onClick={() => { updateLatch(true); scrollBottom(); parent.current?.focus({ preventScroll: true }) }}><ArrowDown size={14} /> Latest</button>}
  </div>
}
