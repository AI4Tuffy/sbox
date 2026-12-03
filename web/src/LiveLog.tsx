import { useEffect, useMemo, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { taskPath, webSocket } from './api'

const previewBytes = 32 * 1024
const frameBytes = 8 * 1024

type LogBuffer = { bytes: Uint8Array; position: number; length: number; next?: number }

function append(buffer: LogBuffer, chunk: Uint8Array) {
  const first = Math.min(chunk.length, previewBytes - buffer.position)
  buffer.bytes.set(chunk.subarray(0, first), buffer.position)
  buffer.bytes.set(chunk.subarray(first), 0)
  buffer.position = (buffer.position + chunk.length) % previewBytes
  buffer.length = Math.min(previewBytes, buffer.length + chunk.length)
}

function preview(buffer: LogBuffer) {
  const start = (buffer.position - buffer.length + previewBytes) % previewBytes
  const first = Math.min(buffer.length, previewBytes - start)
  const bytes = new Uint8Array(buffer.length)
  bytes.set(buffer.bytes.subarray(start, start + first))
  bytes.set(buffer.bytes.subarray(0, buffer.length - first), first)
  // The start of a clipped byte window can be inside a UTF-8 character.
  let boundary = 0
  if ((buffer.next ?? 0) > buffer.length) {
    while (boundary < bytes.length && ((bytes[boundary] ?? 0) & 0xc0) === 0x80) boundary++
  }
  return new TextDecoder().decode(bytes.subarray(boundary), { stream: true })
}

export function LiveLog({ task, execution, enabled, render }: {
  task: string; execution: string; enabled: boolean; render: (text: string) => ReactNode
}) {
  const root = useRef<HTMLDivElement>(null)
  const [intersects, setIntersects] = useState(false)
  const [foreground, setForeground] = useState(() => document.visibilityState === 'visible')
  const [text, setText] = useState('')
  const [status, setStatus] = useState('Waiting for command output')
  const buffer = useMemo<LogBuffer>(() => ({ bytes: new Uint8Array(previewBytes), position: 0, length: 0 }), [task, execution])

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
            buffer.position = buffer.length = 0
            renderFrame()
          }
          anchored = true
          buffer.next = offset
          delay = 250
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

  return <div ref={root}>{text ? render(text) : <div className="log-feedback" role="status">{status}</div>}</div>
}
