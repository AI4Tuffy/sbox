import { CanvasAddon } from '@xterm/addon-canvas'
import { FitAddon } from '@xterm/addon-fit'
import { SearchAddon } from '@xterm/addon-search'
import { WebglAddon } from '@xterm/addon-webgl'
import { Terminal as Xterm } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'
import { Columns2, RotateCw, Search, Terminal as TerminalIcon } from 'lucide-react'
import { memo, useEffect, useMemo, useRef, useState } from 'react'
import { errorMessage, request, taskPath, webSocket } from './api'
import type { Node } from './api'
import { SelectDropdown, Tooltip } from './components/ui'
import type { SelectOption } from './components/ui'

const modes = [
  { value: 'shell', label: '交互终端' },
  { value: 'serial', label: '串口控制台' },
] as const
type Mode = (typeof modes)[number]['value']

const terminalBatch = 64 * 1024
const maximumBuffered = 1024 * 1024

function readXtermTheme() {
  const isLight = document.documentElement.dataset.theme === 'light'
  if (isLight) {
    return {
      background: '#f8f9fb',
      foreground: '#1e2430',
      cursor: '#1e2430',
      selectionBackground: '#c7d2fe',
      black: '#1f2328',
      brightBlack: '#6e7781',
      red: '#cf222e',
      green: '#116329',
      yellow: '#9a6700',
      blue: '#0969da',
      magenta: '#8250df',
      cyan: '#1b7c83',
      white: '#f6f8fa',
    }
  }
  return {
    background: '#0d0e12',
    foreground: '#eceef2',
    cursor: '#eceef2',
    selectionBackground: '#353c4e',
    black: '#111318',
    brightBlack: '#8a92a6',
    red: '#ef4444',
    green: '#10b981',
    yellow: '#f59e0b',
    blue: '#6366f1',
    magenta: '#c586c0',
    cyan: '#4ec9b0',
    white: '#eceef2',
  }
}

export const Terminal = memo(function Terminal({
  task,
  nodes,
  node,
  onSelect,
}: {
  task: string
  nodes: readonly Node[]
  node: string
  onSelect: (node: string) => void
}) {
  const [mode, setMode] = useState<Mode>('shell')
  const [split, setSplit] = useState(false)
  const [secondNode, setSecondNode] = useState<string>(() => nodes.find((n) => n.name !== node)?.name ?? node)
  const [secondMode, setSecondMode] = useState<Mode>(() => (nodes.length > 1 ? 'shell' : 'serial'))
  const [opened, setOpened] = useState<readonly string[]>([])

  // 当节点列表变化时确保副窗格节点有效
  useEffect(() => {
    if (!nodes.length) return
    if (!nodes.some((n) => n.name === secondNode)) {
      setSecondNode(nodes.find((n) => n.name !== node)?.name ?? nodes[0]!.name)
    }
  }, [nodes, node, secondNode])

  // 自动避免双窗格完全重复（节点和模式都相同）
  const toggleSplit = () => {
    if (!split) {
      const otherNode = nodes.find((n) => n.name !== node)?.name
      if (otherNode) {
        setSecondNode(otherNode)
        setSecondMode(mode)
      } else {
        setSecondNode(node)
        setSecondMode(mode === 'shell' ? 'serial' : 'shell')
      }
      setSplit(true)
    } else {
      setSplit(false)
    }
  }

  const effectiveSecondNode = split && secondNode === node && secondMode === mode
    ? (nodes.find((n) => n.name !== node)?.name ?? node)
    : secondNode
  const effectiveSecondMode: Mode = split && effectiveSecondNode === node && secondMode === mode
    ? (mode === 'shell' ? 'serial' : 'shell')
    : secondMode

  const leftKey = JSON.stringify([node, mode])
  const rightKey = JSON.stringify([effectiveSecondNode, effectiveSecondMode])
  const keys = useMemo(
    () => [...new Set([...opened, ...(node ? [leftKey] : []), ...(split && effectiveSecondNode ? [rightKey] : [])])],
    [opened, node, leftKey, split, effectiveSecondNode, rightKey],
  )

  useEffect(() => {
    if (!node) return
    setOpened((prev) => [...new Set([...prev, leftKey, ...(split && effectiveSecondNode ? [rightKey] : [])])])
  }, [leftKey, rightKey, split, node, effectiveSecondNode])

  if (!nodes.length) {
    return (
      <div className="flex h-full flex-col items-center justify-center gap-2 p-6 text-center text-[12.5px] text-[var(--text-muted)]">
        <TerminalIcon size={20} />
        <p>当前会话暂无可用计算节点</p>
      </div>
    )
  }

  return (
    <div className="terminal-layout">
      <div className="flex shrink-0 items-center justify-between border-b border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-3 py-1.5">
        <span className="text-[11.5px] text-[var(--text-secondary)]">
          {split ? '上下分屏终端已开启' : '单窗格终端视图'}
        </span>
        <Tooltip content={split ? '关闭分屏' : '自动分屏（多节点切换节点，单节点切换串口）'}>
          <button
            type="button"
            className={`sbox-btn !h-6 !px-2 !text-[11.5px] ${split ? '!border-[var(--accent-indigo)] !text-[var(--badge-indigo-text)]' : ''}`}
            aria-pressed={split}
            disabled={!node}
            onClick={toggleSplit}
          >
            <Columns2 size={12} />
            <span>{split ? '取消分屏' : '分屏'}</span>
          </button>
        </Tooltip>
      </div>

      <div className={`terminal-panes ${split ? 'split' : ''}`}>
        {keys.map((key) => {
          const [paneNode, paneMode] = JSON.parse(key) as [string, Mode]
          const isLeft = key === leftKey
          const isRight = split && key === rightKey && !isLeft
          const active = isLeft || isRight
          return (
            <div
              key={key}
              hidden={!active}
              className="min-h-0 min-w-0"
              style={{ gridRow: isRight ? 2 : 1 }}
            >
              <TerminalPane
                task={task}
                nodes={nodes}
                node={paneNode}
                mode={paneMode}
                active={active}
                onMode={isRight ? setSecondMode : setMode}
                onSelect={isRight ? setSecondNode : onSelect}
              />
            </div>
          )
        })}
      </div>
    </div>
  )
})

function TerminalPane({
  task,
  nodes,
  node,
  mode,
  active,
  onMode,
  onSelect,
}: {
  task: string
  nodes: readonly Node[]
  node: string
  mode: Mode
  active: boolean
  onMode: (mode: Mode) => void
  onSelect: (node: string) => void
}) {
  const element = useRef<HTMLDivElement>(null)
  const xterm = useRef<Xterm | null>(null)
  const search = useRef<SearchAddon | null>(null)
  const [query, setQuery] = useState('')
  const [attempt, retry] = useState(0)
  const [renderer, renderWith] = useState<'WebGL' | 'Canvas' | 'DOM'>('DOM')
  const [status, setStatus] = useState('正在连接…')
  const [connected, setConnected] = useState(false)

  const nodeOptions = useMemo<SelectOption<string>[]>(
    () =>
      nodes.map((n) => ({
        value: n.name,
        label: n.name,
        badges: [{ label: n.level, tone: 'muted' }],
      })),
    [nodes],
  )

  useEffect(() => {
    if (!element.current) return
    const host = element.current
    const fit = new FitAddon()
    const terminal = new Xterm({
      fontFamily: '"JetBrains Mono Variable", "JetBrains Mono", monospace',
      fontSize: 12.5,
      lineHeight: 1.3,
      cursorBlink: false,
      scrollback: 3000,
      theme: readXtermTheme(),
    })
    xterm.current = terminal
    search.current = new SearchAddon()
    terminal.loadAddon(search.current)
    terminal.loadAddon(fit)
    terminal.open(host)

    const fallbackCanvas = () => {
      try {
        terminal.loadAddon(new CanvasAddon())
        renderWith('Canvas')
      } catch {
        renderWith('DOM')
      }
    }
    let gpu: WebglAddon | undefined
    try {
      gpu = new WebglAddon()
      terminal.loadAddon(gpu)
      gpu.onContextLoss(() => {
        gpu?.dispose()
        gpu = undefined
        fallbackCanvas()
      })
      renderWith('WebGL')
    } catch {
      gpu?.dispose()
      fallbackCanvas()
    }
    fit.fit()

    const themeObserver = new MutationObserver(() => {
      terminal.options.theme = readXtermTheme()
    })
    themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] })

    const observer = new ResizeObserver(() => {
      if (host.clientWidth > 0 && host.clientHeight > 0) fit.fit()
    })
    observer.observe(host)
    return () => {
      themeObserver.disconnect()
      observer.disconnect()
      terminal.dispose()
      xterm.current = null
    }
  }, [])

  useEffect(() => {
    if (!xterm.current || !node) return
    const terminal = xterm.current
    const path = taskPath(task, `terminal?node=${encodeURIComponent(node)}&mode=${mode}`)
    const channel = webSocket(path)
    const abort = new AbortController()
    const encoder = new TextEncoder()
    let timer: number | undefined
    let writing = false
    let pending = 0
    let opened = false
    let headOffset = 0
    let endedByLimit = false
    const queue: Uint8Array<ArrayBufferLike>[] = []
    channel.binaryType = 'arraybuffer'
    setStatus('正在连接…')
    setConnected(false)

    function flush() {
      timer = undefined
      if (abort.signal.aborted || writing || pending === 0) return
      const output = new Uint8Array(Math.min(pending, terminalBatch))
      let written = 0
      while (written < output.byteLength) {
        const head = queue[0]!
        const count = Math.min(head.byteLength - headOffset, output.byteLength - written)
        output.set(head.subarray(headOffset, headOffset + count), written)
        written += count
        pending -= count
        headOffset += count
        if (headOffset === head.byteLength) {
          queue.shift()
          headOffset = 0
        }
      }
      writing = true
      terminal.write(output, () => {
        writing = false
        schedule()
      })
    }

    function schedule() {
      if (abort.signal.aborted || writing || timer !== undefined || !pending) return
      if (pending >= terminalBatch) flush()
      else timer = window.setTimeout(flush, 6)
    }

    const resize = ({ cols, rows }: { cols: number; rows: number }) => {
      if (mode === 'shell' && channel.readyState === WebSocket.OPEN) {
        channel.send(JSON.stringify({ cols, rows }))
      }
    }
    const size = terminal.onResize(resize)
    channel.onopen = () => {
      resize(terminal)
      opened = true
      setConnected(true)
      setStatus('已连接')
    }
    channel.onmessage = (event) => {
      const bytes =
        typeof event.data === 'string' ? encoder.encode(event.data) : new Uint8Array(event.data as ArrayBuffer)
      if (pending + bytes.byteLength > maximumBuffered) {
        endedByLimit = true
        setStatus('终端输出超出缓冲上限，请点击重连继续')
        channel.close(1000, 'terminal backlog')
        return
      }
      if (!bytes.byteLength) return
      queue.push(bytes)
      pending += bytes.byteLength
      schedule()
    }
    channel.onclose = () => {
      if (abort.signal.aborted) return
      setConnected(false)
      if (endedByLimit) return
      if (opened) {
        setStatus('终端连接已断开')
        return
      }
      void request(path, { signal: abort.signal }).then(
        () => {
          if (!abort.signal.aborted) setStatus('终端连接被拒绝')
        },
        (error: unknown) => {
          if (!abort.signal.aborted) setStatus(errorMessage(error))
        },
      )
    }
    const send = (data: Uint8Array) => {
      if (mode !== 'shell' || channel.readyState !== WebSocket.OPEN) return
      if (channel.bufferedAmount + data.byteLength > maximumBuffered) {
        setStatus('终端输入拥塞，请稍候…')
        return
      }
      channel.send(data.slice())
      setStatus((value) => (value === '已连接' ? value : '已连接'))
    }
    const input = terminal.onData((value) => send(encoder.encode(value)))
    const binaryInput = terminal.onBinary((value) =>
      send(Uint8Array.from(value, (byte) => byte.charCodeAt(0))),
    )
    return () => {
      abort.abort()
      channel.close()
      size.dispose()
      input.dispose()
      binaryInput.dispose()
      if (timer !== undefined) clearTimeout(timer)
    }
  }, [task, node, mode, attempt])

  return (
    <div
      style={active ? undefined : { display: 'none' }}
      aria-hidden={!active}
      className="terminal-view"
      data-renderer={renderer}
    >
      <div className="flex flex-wrap items-center gap-1.5 border-b border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-2.5 py-1.5">
        <SelectDropdown
          value={node}
          options={nodeOptions}
          onChange={onSelect}
          disabled={!nodes.length}
          ariaLabel="选择终端节点"
          triggerClassName="!h-6.5 !max-w-[140px] !px-2 !text-[11.5px]"
          menuClassName="!w-44"
        />

        <div className="sbox-segments" role="group" aria-label="终端模式">
          {modes.map((m) => (
            <button
              key={m.value}
              type="button"
              aria-pressed={mode === m.value}
              onClick={() => onMode(m.value)}
            >
              {m.label}
            </button>
          ))}
        </div>

        {mode === 'serial' && (
          <div className="relative flex items-center">
            <Search size={11} className="pointer-events-none absolute left-2 text-[var(--text-muted)]" />
            <input
              aria-label="搜索串口输出"
              type="search"
              placeholder="搜索串口…"
              value={query}
              onChange={(event) => {
                setQuery(event.target.value)
                search.current?.findNext(event.target.value, { incremental: true })
              }}
              onKeyDown={(event) => {
                if (event.nativeEvent.isComposing || event.keyCode === 229) return
                if (event.key === 'Enter') search.current?.findNext(query)
              }}
              className="sbox-input !h-6.5 !w-28 !pl-6 !pr-2 !text-[11.5px]"
            />
          </div>
        )}

        <span className="numeric ml-auto text-[10.5px] text-[var(--text-muted)]">
          {renderer}
          {mode === 'serial' ? ' · 只读' : ''}
        </span>

        <Tooltip content="重新连接终端">
          <button
            type="button"
            className="sbox-icon-btn !h-6.5 !w-6.5"
            aria-label="重新连接终端"
            onClick={() => retry((n) => n + 1)}
            disabled={!node}
          >
            <RotateCw size={12} />
          </button>
        </Tooltip>
      </div>

      <div className="terminal-screen" ref={element} />

      <div
        className={`flex h-6 shrink-0 items-center gap-1.5 border-t border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-2.5 text-[11px] ${
          !connected && status !== '正在连接…' ? 'text-[var(--status-danger)]' : 'text-[var(--text-secondary)]'
        }`}
        role="status"
      >
        <span className={`status-dot ${connected ? 'ok' : 'muted'}`} />
        <span className="truncate">{node ? status : '请选择计算节点'}</span>
      </div>
    </div>
  )
}
