import { createStore } from 'zustand/vanilla'
import { ApiError, errorMessage, json, taskPath, webSocket } from './api'
import type { Task, WireEvent } from './api'

export type Telemetry = {
  cpu_percent: number | null
  ram_bytes: number | null
  ram_limit: number | null
  quota_bytes: number | null
  quota_limit: number | null
  node_pss_bytes: Readonly<Record<string, number | null>>
}
export type Block = {
  id: string
  kind: 'message' | 'thinking' | 'exec' | 'notice'
  at: string
  text: string
  live: boolean
  label: string
  execId?: string
  exit?: number
  elapsed?: number
  serial?: string
  truncated?: boolean
  failed?: boolean
}
export type Branch = { id: string; parent?: string; label: string; at: string; snapshot?: string }
export type Connection = 'connecting' | 'live' | 'reconnecting' | 'unauthorized'

const emptyTelemetry: Telemetry = {
  cpu_percent: null, ram_bytes: null, ram_limit: null, quota_bytes: null, quota_limit: null, node_pss_bytes: {},
}
const maxPreview = 32 * 1024
const maximumPending = 2048
const tokenKinds = ['token', 'assistant_delta', 'message_delta', 'text_delta', 'agent_token']
const knownStates = ['IDLE', 'RUNNING', 'INTERRUPTING', 'PAUSED', 'FAILED']
const textValue = (value: unknown) => typeof value === 'string' ? value : undefined
const numeric = (value: unknown) => typeof value === 'number' && Number.isFinite(value) ? value : undefined
const object = (value: unknown): Record<string, unknown> => value && typeof value === 'object' ? value as Record<string, unknown> : {}

export function createFeed() {
  return createStore(() => ({
    ids: [] as readonly string[],
    blocks: new Map<string, Block>(),
    branches: [] as readonly Branch[],
    telemetry: emptyTelemetry,
    connection: 'connecting' as Connection,
    connectionError: '',
    state: undefined as Task['state'] | undefined,
    spent: undefined as number | undefined,
    taskUpdate: undefined as Task | undefined,
    snapshotsVersion: 0,
    budgetHit: false,
  }))
}

export type Feed = ReturnType<typeof createFeed>

export function connectFeed(taskId: string, feed: Feed, onLogin: () => void) {
  let closed = false
  let socket: WebSocket | undefined
  let retryTimer: number | undefined
  let frame: number | undefined
  let telemetryTimer: number | undefined
  let lastTelemetry = -Infinity
  let nextTelemetry: Telemetry | undefined
  let seq = 0
  let queue: WireEvent[] = []
  let retries = 0
  let replaying = false
  let active: string | undefined
  let lastAssistant: string | undefined
  const abort = new AbortController()

  function sendTelemetry() {
    telemetryTimer = undefined
    if (closed || !nextTelemetry) return
    feed.setState({ telemetry: nextTelemetry })
    nextTelemetry = undefined
    lastTelemetry = performance.now()
  }

  function stageTelemetry(data: Record<string, unknown>) {
    nextTelemetry = {
      cpu_percent: numeric(data.cpu_percent) ?? null,
      ram_bytes: numeric(data.ram_bytes) ?? null,
      ram_limit: numeric(data.ram_limit) ?? null,
      quota_bytes: numeric(data.quota_bytes) ?? null,
      quota_limit: numeric(data.quota_limit) ?? null,
      node_pss_bytes: Object.fromEntries(Object.entries(object(data.node_pss_bytes)).map(([name, value]) => [name, numeric(value) ?? null])),
    }
    if (telemetryTimer !== undefined) return
    const wait = 1000 - (performance.now() - lastTelemetry)
    if (wait <= 0) sendTelemetry()
    else telemetryTimer = window.setTimeout(sendTelemetry, wait)
  }

  function flush() {
    frame = undefined
    if (closed || queue.length === 0) return
    const batch = queue
    queue = []
    const { blocks, ids, branches } = feed.getState()
    const changed: Partial<ReturnType<Feed['getState']>> = {}
    const newIds: string[] = []
    const newBranches: Branch[] = []
    const setBlock = (block: Block) => {
      if (!blocks.has(block.id)) newIds.push(block.id)
      blocks.set(block.id, block)
      changed.blocks = blocks
    }
    const finishActive = () => {
      const previous = active ? blocks.get(active) : undefined
      if (previous?.live) setBlock({ ...previous, live: false })
      active = undefined
    }
    for (const event of batch) {
      if (event.seq <= seq) continue
      seq = event.seq
      const outer = object(event.data)
      const native = object(outer.event)
      const deltaPart = object(native.delta ?? outer.delta)
      const data = { ...outer, ...object(outer.message), ...native, ...object(outer.assistantMessageEvent) }
      const kind = event.kind.toLowerCase().replaceAll(/[.\-]/g, '_')
      const type = (textValue(deltaPart.type) ?? textValue(data.type))?.toLowerCase().replaceAll(/[.\-]/g, '_') || kind
      if (kind === 'telemetry') {
        stageTelemetry(data)
        continue
      }
      const spent = numeric(data.spent_usd) ?? numeric(data.total_usd)
      if (spent !== undefined) changed.spent = spent
      if (kind.includes('budget')) {
        changed.budgetHit = !kind.includes('replenish') && !kind.includes('update') && !kind.includes('resume')
      }
      const state = textValue(data.state)
      if (state && knownStates.includes(state)) {
        changed.state = state as Task['state']
        if (state !== 'RUNNING') finishActive()
      }
      if (kind.startsWith('task_') && typeof data.id === 'string' && Array.isArray(data.nodes)) {
        changed.taskUpdate = data as unknown as Task
      }
      if (kind.includes('snapshot')) {
        changed.snapshotsVersion = (changed.snapshotsVersion ?? feed.getState().snapshotsVersion) + 1
      }
      if (kind.includes('branch') || type === 'session_fork' || type === 'session_switch') {
        const id = textValue(data.session_node_id) ?? textValue(data.branch_id) ?? textValue(data.id)
        if (id) newBranches.push({
          id,
          parent: textValue(data.parent_id),
          label: textValue(data.label) ?? textValue(data.tag) ?? id,
          at: event.at,
          snapshot: textValue(data.snapshot_id),
        })
      }
      const isExec = kind === 'exec' || kind.startsWith('exec_') || type.startsWith('tool_execution_') || Boolean(data.exec_id)
      const argv = Array.isArray(data.argv) ? data.argv.join(' ') : undefined
      const node = textValue(data.node)
      const command = textValue(data.command) ?? (argv && node && !argv.startsWith('sbx exec ') ? `sbx exec ${node} -- ${argv}` : argv)
      const execId = textValue(data.exec_id) ?? textValue(data.toolCallId) ?? textValue(data.id)
      const chunk = textValue(data.delta) ?? textValue(deltaPart.text) ?? textValue(deltaPart.thinking) ?? textValue(data.output) ?? textValue(data.text) ?? textValue(data.preview) ?? textValue(data.message)
      const diagnostic = textValue(data.serial) ?? (Array.isArray(data.serial) ? data.serial.filter((line) => typeof line === 'string').join('\n') : undefined) ?? textValue(data.diagnostic)
      if (isExec && execId) {
        const id = `exec:${execId}`
        const previous = blocks.get(id)
        const exit = numeric(data.exit_code) ?? numeric(data.exit) ?? previous?.exit
        const elapsed = numeric(data.duration_ms) ?? numeric(data.elapsed_ms) ?? previous?.elapsed
        const serial = diagnostic ?? previous?.serial
        const failed = kind.includes('error') || data.isError === true
        const append = kind.includes('output') || kind.includes('log') || type === 'tool_execution_update'
        const output = append ? (previous?.text ?? '') + (chunk ?? '') : (chunk ?? previous?.text ?? '')
        setBlock({
          id, kind: 'exec', at: previous?.at ?? event.at, execId: textValue(data.exec_id) ?? previous?.execId,
          label: command ?? previous?.label ?? textValue(data.toolName) ?? `sbx exec ${textValue(data.node) ?? execId}`,
          live: !failed && exit === undefined && !kind.includes('exit') && !kind.includes('finish') && !type.includes('_end'),
          text: output.slice(-maxPreview), exit, elapsed, serial, failed,
          truncated: data.truncated === true || previous?.truncated || output.length > maxPreview,
        })
        continue
      }
      if (kind === 'runtime_error' && diagnostic) {
        setBlock({ id: `event:${event.seq}`, kind: 'exec', at: event.at, label: `${node ?? 'Node'} serial diagnostics`, text: chunk ?? '', live: false, failed: true, serial: diagnostic })
        continue
      }
      const messageType = textValue(data.role) ?? 'assistant'
      const thinking = type.includes('thinking') || kind.includes('thinking')
      const delta = thinking || tokenKinds.includes(type) || tokenKinds.includes(kind) || type === 'message_update'
      const ended = ['message_end', 'text_end', 'thinking_end', 'message_stop', 'content_block_stop', 'assistant'].includes(type) || kind === 'agent_done'
      const user = kind.startsWith('user_') || ['prompt', 'steer', 'follow_up'].includes(kind)
      if (kind === 'agent_raw' && messageType === 'user') continue
      if (type === 'message_start' || user) lastAssistant = undefined
      const message = delta || ended || kind === 'message' || kind === 'assistant' || user
      if (message) {
        const idFromEvent = textValue(data.block_id) ?? textValue(data.message_id)
        const eventBlock = idFromEvent ? `${thinking ? 'thinking' : 'message'}:${idFromEvent}` : undefined
        const previousId = eventBlock ?? (messageType === 'assistant' && !user ? active ?? (ended && !thinking ? lastAssistant : undefined) : undefined)
        const previous = previousId ? blocks.get(previousId) : undefined
        const compatible = previous?.kind === (thinking ? 'thinking' : 'message')
        const messageText = chunk ?? textValue(data.content) ?? (Array.isArray(data.content) ? data.content.map((part) => textValue(object(part).text) ?? '').join('') : '')
        if (!messageText && ended) {
          if (compatible && previous) setBlock({ ...previous, live: false })
          if (!eventBlock || eventBlock === active) finishActive()
          continue
        }
        if (!messageText) continue
        if (!compatible || (eventBlock && eventBlock !== active)) finishActive()
        const id = compatible && previous ? previous.id : eventBlock ?? `event:${event.seq}`
        const live = delta && !ended
        setBlock({
          id, kind: thinking ? 'thinking' : 'message', at: compatible && previous ? previous.at : event.at,
          text: delta && !ended && compatible && previous ? previous.text + messageText : messageText,
          label: thinking ? 'Thinking' : messageType === 'user' || user ? 'You' : 'Agent',
          live,
        })
        if (!thinking && !user) lastAssistant = id
        active = live ? id : undefined
        continue
      }
      if (chunk || kind.includes('error') || kind.includes('interrupt') || kind.includes('budget') || kind.includes('snapshot')) {
        setBlock({ id: `event:${event.seq}`, kind: 'notice', at: event.at, label: kind.replaceAll('_', ' '), text: chunk ?? textValue(data.reason) ?? textValue(data.error) ?? textValue(data.tag) ?? '', live: false })
      }
    }
    if (newIds.length) changed.ids = [...ids, ...newIds]
    if (newBranches.length) changed.branches = [...branches, ...newBranches]
    if (Object.keys(changed).length) feed.setState(changed)
  }

  function push(event: WireEvent) {
    if (event.task_id !== taskId || !Number.isSafeInteger(event.seq) || event.seq <= seq) return
    queue.push(event)
    if (frame === undefined) frame = requestAnimationFrame(flush)
  }

  function scheduleReconnect() {
    if (closed || retryTimer !== undefined) return
    retryTimer = window.setTimeout(() => {
      retryTimer = undefined
      if (queue.length >= maximumPending) {
        scheduleReconnect()
        return
      }
      open()
    }, Math.min(4000, 250 * 2 ** Math.min(retries, 4)))
  }

  async function replay() {
    if (replaying || closed) return
    replaying = true
    try {
      let cursor = queue.at(-1)?.seq ?? seq
      while (!closed) {
        const events = await json<WireEvent[]>(taskPath(taskId, `events?since_seq=${cursor}`), { signal: abort.signal })
        const last = events.at(-1)
        if (!last || closed) break
        if (last.seq <= cursor) throw new Error('Event replay did not advance.')
        if (queue.length + events.length > maximumPending) {
          await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
          if (closed) break
        }
        for (const event of events) push(event)
        cursor = last.seq
        if (events.length < 128) break
      }
    } catch (error) {
      if (closed) return
      if (error instanceof ApiError && error.status === 401) {
        feed.setState({ connection: 'unauthorized' })
        onLogin()
      } else feed.setState({ connectionError: errorMessage(error) })
    } finally {
      replaying = false
    }
  }

  function open() {
    if (closed) return
    const channel = webSocket(taskPath(taskId, `stream?since_seq=${seq}`))
    socket = channel
    let saturated = false
    channel.onopen = () => {
      retries = 0
      feed.setState({ connection: 'live', connectionError: '' })
    }
    channel.onmessage = (message) => {
      // Keep accepting a bounded prefix. The next stream starts at the last committed sequence.
      if (closed || saturated) return
      try {
        push(JSON.parse(message.data) as WireEvent)
        if (queue.length >= maximumPending) {
          saturated = true
          channel.close(1000, 'replay after backpressure')
        }
      } catch (error) {
        feed.setState({ connectionError: errorMessage(error) })
        channel.close(1002, 'invalid event frame')
      }
    }
    channel.onclose = () => {
      if (closed) return
      retries++
      feed.setState({ connection: 'reconnecting' })
      if (retries < 2) scheduleReconnect()
      else void replay().then(scheduleReconnect)
    }
  }

  open()
  return () => {
    closed = true
    abort.abort()
    socket?.close()
    if (retryTimer !== undefined) clearTimeout(retryTimer)
    if (telemetryTimer !== undefined) clearTimeout(telemetryTimer)
    if (frame !== undefined) cancelAnimationFrame(frame)
    queue = []
  }
}
