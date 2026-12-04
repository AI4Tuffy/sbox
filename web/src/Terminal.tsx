import { CanvasAddon } from '@xterm/addon-canvas'
import { SearchAddon } from '@xterm/addon-search'
import { FitAddon } from '@xterm/addon-fit'
import { WebglAddon } from '@xterm/addon-webgl'
import { Terminal as Xterm } from '@xterm/xterm'
import '@xterm/xterm/css/xterm.css'
import { RotateCw, Terminal as TerminalIcon } from 'lucide-react'
import { memo, useEffect, useRef, useState } from 'react'
import { errorMessage, request, taskPath, webSocket } from './api'
import type { Node } from './api'
import { Segments } from './Controls'

const modes = [{ value: 'shell', label: 'Interactive Shell' }, { value: 'serial', label: 'Serial Console' }] as const
type Mode = (typeof modes)[number]['value']
const terminalBatch = 64 * 1024
const maximumBuffered = 1024 * 1024

export const Terminal = memo(function Terminal({ task, nodes, node, onSelect }: {
  task: string
  nodes: readonly Node[]
  node: string
  onSelect: (node: string) => void
}) {
  const [mode, setMode] = useState<Mode>('shell')
  const [split,setSplit]=useState(false)
  const [second,setSecond]=useState(nodes.find(n=>n.name!==node)?.name??node)
  const [secondMode,setSecondMode]=useState<Mode>('serial')
  const [opened,setOpened]=useState<readonly string[]>([])
  const left=JSON.stringify([node,mode]),right=JSON.stringify([second,secondMode])
  const keys=[...new Set([...opened,left,...(split?[right]:[])])]
  useEffect(()=>{setOpened(previous=>[...new Set([...previous,left,...(split?[right]:[])])])},[left,right,split])
  return <div className="terminal-layout"><div className="terminal-split-bar"><button className="button" aria-pressed={split} disabled={!node} onClick={()=>setSplit(!split)}>Split</button></div><div className={'terminal-panes '+(split?'split':'')}>{keys.map(key=>{
    const [name,type]=JSON.parse(key) as [string,Mode]
    const isLeft=key===left,isRight=split && key===right && !isLeft
    return <div key={key} hidden={!isLeft&&!isRight} style={{gridColumn:isLeft?1:2,gridRow:1}}><TerminalPane task={task} nodes={nodes} node={name} mode={type} active={isLeft||isRight} onMode={isRight?setSecondMode:setMode} onSelect={isRight?setSecond:onSelect}/></div>
  })}{split&&left===right&&<div><label>Second node<select value={second} onChange={e=>setSecond(e.target.value)}>{nodes.map(n=><option key={n.name}>{n.name}</option>)}</select></label><Segments label="Second terminal mode" options={modes} value={secondMode} onChange={setSecondMode}/></div>}</div></div>
})

function TerminalPane({ task, nodes, node, mode, active, onMode, onSelect }: {
  task: string; nodes: readonly Node[]; node: string; mode: Mode; active: boolean; onMode: (mode: Mode) => void; onSelect: (node: string) => void
}) {
  const element = useRef<HTMLDivElement>(null)
  const xterm = useRef<Xterm | null>(null)
  const search = useRef<SearchAddon | null>(null)
  const [query, setQuery] = useState('')
  const [attempt, retry] = useState(0)
  const [renderer, renderWith] = useState<'WebGL' | 'Canvas' | 'DOM'>('DOM')
  const [status, setStatus] = useState('')
  const [connected, setConnected] = useState(false)
  useEffect(() => {
    if (!element.current) return
    const host = element.current
    const fit = new FitAddon()
    const terminal = new Xterm({
      fontFamily: '"JetBrains Mono Variable", monospace', fontSize: 12, lineHeight: 1.2,
      cursorBlink: false, scrollback: 3000,
      theme: { background: '#090A0D', foreground: '#ECEEF2', cursor: '#ECEEF2', selectionBackground: '#353C4E', black: '#111318', brightBlack: '#8A92A6', red: '#EF4444', green: '#10B981', yellow: '#F59E0B', blue: '#6366F1' },
    })
    xterm.current = terminal
    search.current = new SearchAddon()
    terminal.loadAddon(search.current)
    terminal.loadAddon(fit)
    terminal.open(host)
    const canvas = () => {
      try {
        terminal.loadAddon(new CanvasAddon())
        renderWith('Canvas')
      } catch (error) {
        console.warn('Canvas renderer is unavailable', error)
        renderWith('DOM')
      }
    }
    let gpu: WebglAddon | undefined
    try {
      gpu = new WebglAddon()
      terminal.loadAddon(gpu)
      gpu.onContextLoss(() => { gpu?.dispose(); gpu = undefined; canvas() })
      renderWith('WebGL')
    } catch (error) {
      console.warn('WebGL renderer is unavailable', error)
      gpu?.dispose()
      canvas()
    }
    fit.fit()
    const observer = new ResizeObserver(() => { if (host.clientWidth > 0 && host.clientHeight > 0) fit.fit() })
    observer.observe(host)
    return () => {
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
    setStatus('Connecting…')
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
      terminal.write(output, () => { writing = false; schedule() })
    }

    function schedule() {
      if (abort.signal.aborted || writing || timer !== undefined || !pending) return
      if (pending >= terminalBatch) flush()
      else timer = window.setTimeout(flush, 6)
    }

    const resize = ({cols, rows}: {cols: number; rows: number}) => {
      if (mode === 'shell' && channel.readyState === WebSocket.OPEN) channel.send(JSON.stringify({cols, rows}))
    }
    const size = terminal.onResize(resize)
    channel.onopen = () => {
      resize(terminal)
      opened = true
      setConnected(true)
      setStatus('Connected')
    }
    channel.onmessage = (event) => {
      const bytes = typeof event.data === 'string' ? encoder.encode(event.data) : new Uint8Array(event.data as ArrayBuffer)
      if (pending + bytes.byteLength > maximumBuffered) {
        endedByLimit = true
        setStatus('Terminal stream exceeded the buffer limit. Reconnect to continue.')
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
      if (opened) { setStatus('Terminal disconnected'); return }
      void request(path, { signal: abort.signal }).then(() => {
        if (!abort.signal.aborted) setStatus('Terminal connection was refused.')
      }, (error: unknown) => {
        if (!abort.signal.aborted) setStatus(errorMessage(error))
      })
    }
    const send = (data: Uint8Array) => {
      if (mode !== 'shell' || channel.readyState !== WebSocket.OPEN) return
      if (channel.bufferedAmount + data.byteLength > maximumBuffered) {
        setStatus('Terminal input is backed up. Wait for the connection to catch up.')
        return
      }
      channel.send(data.slice())
      setStatus((value) => value === 'Connected' ? value : 'Connected')
    }
    const input = terminal.onData((value) => send(encoder.encode(value)))
    const binaryInput = terminal.onBinary((value) => send(Uint8Array.from(value, (byte) => byte.charCodeAt(0))))
    return () => {
      abort.abort()
      channel.close()
      size.dispose()
      input.dispose()
      binaryInput.dispose()
      if (timer !== undefined) clearTimeout(timer)
    }
  }, [task, node, mode, attempt])

  return <div style={active ? undefined : {display:"none"}} aria-hidden={!active} className={active ? "terminal-view" : "terminal-pane-hidden"} data-renderer={renderer}>
    <div className="terminal-toolbar">
      <label className="terminal-node"><TerminalIcon size={15} /><select aria-label="Terminal node" value={node} onChange={(event) => onSelect(event.target.value)} disabled={!nodes.length}>
        {!nodes.length && <option value="">No nodes</option>}{nodes.map(({ name }) => <option key={name}>{name}</option>)}
      </select></label>
      <Segments label="Terminal mode" options={modes} value={mode} onChange={onMode} />
      {mode === 'serial' && <input aria-label="Search serial output" type="search" value={query} onChange={event => { setQuery(event.target.value); search.current?.findNext(event.target.value, {incremental:true}) }} onKeyDown={event => { if(event.key === 'Enter') search.current?.findNext(query) }} />}
      <span className="renderer-label">{renderer}{mode === 'serial' ? ' · Read-only' : ''}</span>
      <button className="icon-button" aria-label="Reconnect terminal" title="Reconnect terminal" onClick={() => retry(attempt + 1)} disabled={!node}><RotateCw size={14} /></button>
    </div>
    <div className={active ? "terminal-screen" : "terminal-screen-hidden"} ref={element} />
    <div className={active ? `terminal-status ${!connected && status !== "Connecting…" ? "form-error" : ""}` : "terminal-status-hidden"} role="status"><span className={`status-dot ${connected ? 'ok' : 'muted'}`} />{node ? status : 'Select a compute node.'}</div>
  </div>
}
