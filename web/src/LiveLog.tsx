import { useEffect, useMemo, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { taskPath, webSocket } from './api'

const previewBytes = 32 * 1024
const frameBytes = 8 * 1024

type LogBlock = { bytes: Uint8Array; text: string }
type LogBuffer = { blocks: LogBlock[]; pending: Uint8Array; length: number; next?: number }
const blockSize = 1024
const decoder = new TextDecoder()

function append(buffer: LogBuffer, chunk: Uint8Array) {
  const data = new Uint8Array(buffer.pending.length + chunk.length)
  data.set(buffer.pending)
  data.set(chunk, buffer.pending.length)
  buffer.length += chunk.length
  let start = 0
  while (data.length - start >= blockSize + 4) {
    let end = start + blockSize
    // A valid code point spans at most four bytes at a block boundary.
    while (end < start + blockSize + 3 && (data[end]! & 0xc0) === 0x80) end++
    const bytes = data.slice(start, end)
    buffer.blocks.push({ bytes, text: decoder.decode(bytes) })
    start = end
  }
  buffer.pending = data.slice(start)
  while (buffer.blocks.length && buffer.length - buffer.blocks[0]!.bytes.length >= previewBytes) {
    buffer.length -= buffer.blocks.shift()!.bytes.length
  }
}

function preview(buffer: LogBuffer) {
  let trim = Math.max(0, buffer.length - previewBytes)
  const clipped = (buffer.next ?? 0) > Math.min(buffer.length, previewBytes)
  const parts = buffer.blocks.map((block, i) => {
    if (i || !clipped) return block.text
    while (trim < block.bytes.length && (block.bytes[trim]! & 0xc0) === 0x80) trim++
    return decoder.decode(block.bytes.subarray(trim))
  })
  let start = 0
  if (!parts.length && clipped) while (start < buffer.pending.length && (buffer.pending[start]! & 0xc0) === 0x80) start++
  parts.push(new TextDecoder().decode(buffer.pending.subarray(start), { stream: true }))
  return parts.join('')
}

export function LiveLog({ task, execution, enabled, render }: {
  task: string; execution: string; enabled: boolean; render: (text: string) => ReactNode
}) {
  const root = useRef<HTMLDivElement>(null)
  const [intersects, setIntersects] = useState(false)
  const [foreground, setForeground] = useState(() => document.visibilityState === 'visible')
  const [text, setText] = useState('')
  const [status, setStatus] = useState('Waiting for command output')
  const buffer = useMemo<LogBuffer>(() => ({ blocks: [], pending: new Uint8Array(), length: 0 }), [task, execution])

  useEffect(() => {
    const element = root.current
    if (!element || !enabled) { setIntersects(false); return }
    const observer = new IntersectionObserver(([entry]) => setIntersects(entry?.isIntersecting ?? false))
    observer.observe(element)
    function visibility() { setForeground(document.visibilityState === 'visible') }
    document.addEventListener('visibilitychange', visibility)
    visibility()
    return () => {
      observer.disconnect()
      document.removeEventListener('visibilitychange', visibility)
    }
  }, [enabled])

  useEffect(() => {
    if (!enabled || !foreground || !intersects) return
    let stopped = false
    let socket: WebSocket | undefined
    let retry: ReturnType<typeof setTimeout> | undefined
    let redraw: number | undefined
    let delay = 250
    const renderFrame = () => {
      if (redraw !== undefined) return
      redraw = requestAnimationFrame(() => {
        redraw = undefined
        setText(preview(buffer))
      })
    }
    function connect() {
      if (stopped || document.visibilityState !== 'visible') return
      const cursor = buffer.next === undefined ? '' : `?offset=${buffer.next}`
      const channel = webSocket(taskPath(task, `logs/${encodeURIComponent(execution)}/stream${cursor}`))
      socket = channel
      channel.binaryType = 'arraybuffer'
      let anchored = false
      channel.onopen = () => { if (!stopped) setStatus('Waiting for command output') }
      channel.onmessage = ({ data }) => {
        if (stopped) return
        if (typeof data === 'string') {
          let offset: unknown
          try { offset = JSON.parse(data)?.offset } catch { channel.close(); return }
          if (typeof offset !== 'number' || !Number.isSafeInteger(offset) || offset < 0) { channel.close(); return }
          if (buffer.next !== offset) {
            buffer.length = 0
            buffer.blocks = []
            buffer.pending = new Uint8Array()
          }
          anchored = true
          buffer.next = offset
          delay = 250
          renderFrame()
        } else if (anchored && buffer.next !== undefined && data instanceof ArrayBuffer && data.byteLength <= frameBytes) {
          append(buffer, new Uint8Array(data))
          buffer.next += data.byteLength
          renderFrame()
        } else channel.close()
      }
      channel.onclose = ({ code }) => {
        if (stopped) return
        if (code === 1000) { setStatus('Command output complete'); return }
        setStatus('Reconnecting live output')
        retry = setTimeout(connect, delay)
        delay = Math.min(4000, delay * 2)
      }
    }
    connect()
    return () => {
      stopped = true
      if (retry !== undefined) clearTimeout(retry)
      if (redraw !== undefined) cancelAnimationFrame(redraw)
      socket?.close()
    }
  }, [buffer, enabled, execution, foreground, intersects, task])

  return <div className="live-command-output" ref={root}>{text ? render(text) : <div className="log-feedback" role="status">{status}</div>}</div>
}
