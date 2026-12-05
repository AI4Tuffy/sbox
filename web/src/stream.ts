import { createStore } from 'zustand/vanilla'
import { ApiError, errorMessage, request, taskPath, webSocket } from './api'
import type { Task, WireEvent } from './api'
import { STREAM_LABELS } from './i18n'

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
  role?: 'user' | 'assistant'
  attachments?: string[]
  execId?: string
  liveLog?: boolean
  exit?: number
  elapsed?: number
  serial?: string
  truncated?: boolean
  failed?: boolean
}

export type Branch = { id: string; parent?: string; label: string; at: string; snapshot?: string }
export type Connection = 'connecting' | 'live' | 'reconnecting' | 'unauthorized'

export type FeedState = {
  ids: readonly string[]
  blocks: Map<string, Block>
  branches: readonly Branch[]
  telemetry: Telemetry
  connection: Connection
  connectionError: string
  state: Task['state'] | undefined
  spent: number | undefined
  taskUpdate: Task | undefined
  snapshotsVersion: number
  filesVersion: number
  deliverablesVersion: number
  reportsVersion: number
  contextUsed: number | undefined
  compacting: boolean
  compactingAuto: boolean
  checkpointError: string
  budgetHit: boolean
  oldestSeq: number | null
  latestSeq: number
  hasOlder: boolean
  loadingInitial: boolean
  loadingOlder: boolean
  loadOlder: () => Promise<void>
}

const emptyTelemetry: Telemetry = {
  cpu_percent: null,
  ram_bytes: null,
  ram_limit: null,
  quota_bytes: null,
  quota_limit: null,
  node_pss_bytes: {},
}

const maxPreview = 32 * 1024
const pageLimit = 30
const maximumPending = 2048
const maximumPendingBytes = 4 * 1024 * 1024
const knownStates = new Set<string>(['QUEUED', 'IDLE', 'RUNNING', 'INTERRUPTING', 'PAUSED', 'FAILED'])

const pureMetaKinds = new Set<string>([
  'telemetry',
  'task_created',
  'task_updated',
  'task_state',
  'board_updated',
  'master_unread',
  'task_deleted',
  'billing_estimated',
  'deliverable_saved',
  'worker_report',
  'snapshot_created',
  'snapshot_deleted',
  'snapshot_restored',
])

const ignoredAgentRawTypes = new Set<string>([
  'response',
  'control_response',
  'system',
  'agent_start',
  'agent_end',
  'turn_start',
  'turn_end',
  'toolcall_start',
  'toolcall_delta',
  'toolcall_end',
  'input_json_delta',
  'signature_delta',
])

const ignoredRoles = new Set<string>(['user', 'toolresult', 'tool_result', 'tool', 'system'])

const textValue = (value: unknown): string | undefined => (typeof value === 'string' ? value : undefined)
const numeric = (value: unknown): number | undefined =>
  typeof value === 'number' && Number.isFinite(value) ? value : undefined
const emptyObject: Record<string, unknown> = Object.freeze({})
const object = (value: unknown): Record<string, unknown> =>
  value && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : emptyObject

const eventNames = new Map<string, string>()
function eventName(value: string): string {
  const known = eventNames.get(value)
  if (known !== undefined) return known
  const normalized = value.toLowerCase().replaceAll(/[.\-]/g, '_')
  if (eventNames.size < 128 && value.length <= 64) eventNames.set(value, normalized)
  return normalized
}

function utf8Bytes(text: string): number {
  let size = text.length
  const nonAscii = text.search(/[^\x00-\x7f]/)
  if (nonAscii < 0) return size
  for (let index = nonAscii; index < text.length; index++) {
    const code = text.charCodeAt(index)
    if (code < 0x80) continue
    if (code < 0x800) {
      size++
      continue
    }
    size += 2
    if (code >= 0xd800 && code <= 0xdbff) {
      const following = text.charCodeAt(index + 1)
      if (following >= 0xdc00 && following <= 0xdfff) index++
    }
  }
  return size
}

function parseHeaderInt(header: string | null): number | null {
  if (header === null || header.trim() === '') return null
  const parsed = Number.parseInt(header, 10)
  return Number.isSafeInteger(parsed) ? parsed : null
}

function normalizeCommand(cmd?: string): string | undefined {
  if (!cmd) return undefined
  const trimmed = cmd.trim().replace(/\s+/g, ' ')
  return trimmed.length > 0 ? trimmed : undefined
}

function extractSerial(data: Record<string, unknown>): string | undefined {
  const direct = textValue(data.serial)
  if (direct) return direct
  if (Array.isArray(data.serial)) {
    const joined = data.serial.filter((line): line is string => typeof line === 'string').join('\n')
    if (joined) return joined
  }
  return textValue(data.diagnostic)
}

function extractUsageTokens(usageObj: Record<string, unknown>): number | undefined {
  const input = numeric(usageObj.input) ?? numeric(usageObj.input_tokens)
  if (input === undefined) return undefined
  const cacheRead = numeric(usageObj.cacheRead) ?? numeric(usageObj.cache_read_input_tokens) ?? 0
  const cacheWrite = numeric(usageObj.cacheWrite) ?? numeric(usageObj.cache_creation_input_tokens) ?? 0
  return input + cacheRead + cacheWrite
}

function extractToolText(value: unknown): string | undefined {
  if (typeof value === 'string') return value
  const obj = object(value)
  if (obj !== emptyObject) {
    const direct = textValue(obj.text) ?? textValue(obj.output) ?? textValue(obj.stdout)
    if (direct !== undefined) return direct
    if (Array.isArray(obj.content)) {
      const parts = obj.content
        .map((part) => textValue(object(part).text) ?? '')
        .filter(Boolean)
      if (parts.length) return parts.join('\n')
    }
  }
  return undefined
}

type StreamKind = 'thinking' | 'message'

type ReducerRuntime = {
  /** 按 contentIndex / index 追踪当前正在流式输出的块，替代单一 active 指针 */
  activeBlocks: Map<number, { id: string; kind: StreamKind }>
  /** 记录已收到 *_start 但尚未产生非空文本的槽位类型（绝不创建空块） */
  pendingSlots: Map<number, StreamKind>
  /** 当前 assistant 消息是否已通过 delta 流式落块 */
  streamedInMessage: boolean
  /** Claude stream_event 当前消息 ID */
  currentMessageId: string | undefined
  /** 已流式渲染过的 Claude message.id，用于对末尾完整 assistant 快照去重 */
  seenMessageIds: Set<string>
  /** 用于将同一命令的后端 exec.* 与 Pi tool_execution_* 归并到同一块 */
  cmdToBlockId: Map<string, string>
  /** toolCallId / exec_id → 规范 block id */
  execAlias: Map<string, string>
}

function createReducerRuntime(): ReducerRuntime {
  return {
    activeBlocks: new Map(),
    pendingSlots: new Map(),
    streamedInMessage: false,
    currentMessageId: undefined,
    seenMessageIds: new Set(),
    cmdToBlockId: new Map(),
    execAlias: new Map(),
  }
}

type ReduceContext = {
  blocks: Map<string, Block>
  newIds: string[]
  newBranches: Branch[]
  previewsToClip: Set<string>
  changed: Partial<FeedState>
  baseState: FeedState
  stageTelemetry?: (data: Record<string, unknown>) => void
  isHistorical?: boolean
}

function applyEvents(events: readonly WireEvent[], runtime: ReducerRuntime, ctx: ReduceContext) {
  const { blocks, newIds, newBranches, previewsToClip, changed, baseState } = ctx

  const setBlock = (block: Block) => {
    if (!blocks.has(block.id)) newIds.push(block.id)
    blocks.set(block.id, block)
    changed.blocks = blocks
  }

  const finalizeSlot = (index: number) => {
    const slot = runtime.activeBlocks.get(index)
    if (slot) {
      const existing = blocks.get(slot.id)
      if (existing?.live) setBlock({ ...existing, live: false })
      runtime.activeBlocks.delete(index)
    }
    runtime.pendingSlots.delete(index)
  }

  const finalizeAllSlots = () => {
    for (const slot of runtime.activeBlocks.values()) {
      const existing = blocks.get(slot.id)
      if (existing?.live) setBlock({ ...existing, live: false })
    }
    runtime.activeBlocks.clear()
    runtime.pendingSlots.clear()
  }

  const appendStreamDelta = (
    event: WireEvent,
    index: number,
    kind: StreamKind,
    deltaText: string,
  ) => {
    if (!deltaText) return
    const existingSlot = runtime.activeBlocks.get(index)
    if (existingSlot && existingSlot.kind === kind) {
      const prev = blocks.get(existingSlot.id)
      if (prev) {
        setBlock({ ...prev, text: prev.text + deltaText, live: !ctx.isHistorical })
        runtime.streamedInMessage = true
        if (runtime.currentMessageId) runtime.seenMessageIds.add(runtime.currentMessageId)
        return
      }
    }
    if (existingSlot) finalizeSlot(index)
    const id = `stream:${event.seq}:${index}`
    runtime.activeBlocks.set(index, { id, kind })
    runtime.pendingSlots.delete(index)
    runtime.streamedInMessage = true
    if (runtime.currentMessageId) runtime.seenMessageIds.add(runtime.currentMessageId)
    setBlock({
      id,
      kind,
      at: event.at,
      text: deltaText,
      live: !ctx.isHistorical,
      label: kind === 'thinking' ? STREAM_LABELS.thinking : STREAM_LABELS.assistant,
      role: kind === 'message' ? 'assistant' : undefined,
    })
  }

  const emitStaticContent = (event: WireEvent, content: unknown) => {
    if (typeof content === 'string') {
      if (!content) return
      setBlock({
        id: `event:${event.seq}`,
        kind: 'message',
        at: event.at,
        text: content,
        live: false,
        label: STREAM_LABELS.assistant,
        role: 'assistant',
      })
      return
    }
    if (!Array.isArray(content)) return
    content.forEach((rawPart, idx) => {
      const part = object(rawPart)
      const partType = eventName(textValue(part.type) ?? '')
      if (partType === 'thinking') {
        const text = textValue(part.thinking) ?? textValue(part.text)
        if (!text) return
        setBlock({
          id: `event:${event.seq}:t${idx}`,
          kind: 'thinking',
          at: event.at,
          text,
          live: false,
          label: STREAM_LABELS.thinking,
        })
      } else if (partType === 'text' || partType === '') {
        const text = textValue(part.text)
        if (!text) return
        setBlock({
          id: `event:${event.seq}:m${idx}`,
          kind: 'message',
          at: event.at,
          text,
          live: false,
          label: STREAM_LABELS.assistant,
          role: 'assistant',
        })
      }
    })
  }

  const upsertExec = (
    event: WireEvent,
    opts: {
      source: 'backend' | 'pi_tool'
      rawId: string
      execId?: string
      command?: string
      toolName?: string
      node?: string
      output?: string
      appendOutput: boolean
      exit?: number
      elapsed?: number
      serial?: string
      live: boolean
      liveLog?: boolean
      failed?: boolean
      truncated?: boolean
    },
  ) => {
    const normCmd = normalizeCommand(opts.command)
    let blockId = runtime.execAlias.get(opts.rawId)

    // 后端 exec.* 与 Pi tool_execution_* 按规范化命令去重
    if (!blockId && normCmd) {
      const matched = runtime.cmdToBlockId.get(normCmd)
      if (matched) {
        const existing = blocks.get(matched)
        if (existing && existing.kind === 'exec') {
          blockId = matched
          runtime.execAlias.set(opts.rawId, blockId)
        }
      }
    }

    if (!blockId) {
      blockId = `exec:${opts.rawId}`
      runtime.execAlias.set(opts.rawId, blockId)
    }
    if (normCmd) runtime.cmdToBlockId.set(normCmd, blockId)

    const previous = blocks.get(blockId)
    // 若同一命令已由后端 exec.* 接管（有 execId），忽略 Pi tool_execution_* 的重复输出与状态覆盖
    if (opts.source === 'pi_tool' && previous?.execId && !opts.execId) {
      return
    }

    const exit = opts.exit ?? previous?.exit
    const elapsed = opts.elapsed ?? previous?.elapsed
    const serial = opts.serial ?? previous?.serial
    const failed = Boolean(opts.failed || previous?.failed)
    const nextOutput = opts.appendOutput
      ? `${previous?.text ?? ''}${opts.output ?? ''}`
      : opts.output ?? previous?.text ?? ''

    if (nextOutput.length > maxPreview) previewsToClip.add(blockId)
    const live = !ctx.isHistorical && opts.live && !failed && exit === undefined

    setBlock({
      id: blockId,
      kind: 'exec',
      at: previous?.at ?? event.at,
      execId: opts.execId ?? previous?.execId,
      liveLog: opts.liveLog || previous?.liveLog,
      label: opts.command ?? previous?.label ?? opts.toolName ?? `sbx exec ${opts.node ?? opts.rawId}`,
      live,
      text: nextOutput,
      exit,
      elapsed,
      serial,
      failed,
      truncated: Boolean(opts.truncated || previous?.truncated || nextOutput.length > maxPreview),
    })

    if (!live && normCmd && runtime.cmdToBlockId.get(normCmd) === blockId) {
      // 保留短窗口去重映射，防止稍后到达的配对事件新建重复块
      if (runtime.cmdToBlockId.size > 64) {
        const oldest = runtime.cmdToBlockId.keys().next().value
        if (oldest !== undefined) runtime.cmdToBlockId.delete(oldest)
      }
    }
  }

  for (const event of events) {
    const outer = object(event.data)
    const kind = eventName(event.kind)

    // 1. 纯状态/元事件：只更新 store 字段，绝不生成聊天流杂项块
    if (pureMetaKinds.has(kind)) {
      if (kind === 'telemetry') {
        ctx.stageTelemetry?.(outer)
        continue
      }
      const spent = numeric(outer.spent_usd) ?? numeric(outer.total_usd)
      if (spent !== undefined) changed.spent = spent

      if (kind === 'task_created' || kind === 'task_updated' || kind === 'task_state') {
        const state = textValue(outer.state)
        if (state && knownStates.has(state)) {
          changed.state = state as Task['state']
          if (state !== 'RUNNING') finalizeAllSlots()
        }
        if (typeof outer.id === 'string' && Array.isArray(outer.nodes)) {
          changed.taskUpdate = outer as unknown as Task
        }
        continue
      }
      if (kind === 'deliverable_saved') {
        changed.deliverablesVersion = (changed.deliverablesVersion ?? baseState.deliverablesVersion) + 1
        changed.filesVersion = (changed.filesVersion ?? baseState.filesVersion) + 1
        continue
      }
      if (kind === 'worker_report') {
        changed.reportsVersion = (changed.reportsVersion ?? baseState.reportsVersion) + 1
        changed.filesVersion = (changed.filesVersion ?? baseState.filesVersion) + 1
        continue
      }
      if (kind === 'snapshot_created' || kind === 'snapshot_deleted' || kind === 'snapshot_restored') {
        changed.checkpointError = ''
        changed.snapshotsVersion = (changed.snapshotsVersion ?? baseState.snapshotsVersion) + 1
        const branchId = textValue(outer.session_node_id) ?? textValue(outer.branch_id)
        if (branchId) {
          newBranches.push({
            id: branchId,
            parent: textValue(outer.parent_id),
            label: textValue(outer.label) ?? textValue(outer.tag) ?? branchId,
            at: event.at,
            snapshot: textValue(outer.snapshot_id) ?? textValue(outer.id),
          })
        }
        continue
      }
      continue
    }

    // 2. 忽略 agent_stderr 刷屏
    if (kind === 'agent_stderr') {
      continue
    }

    // 3. 快照错误：仅更新 checkpointError，不向对话流灌杂项
    if (kind === 'snapshot_error') {
      changed.checkpointError = textValue(outer.text) ?? textValue(outer.error) ?? STREAM_LABELS.checkpointUnavailable
      continue
    }

    // 4. 分支 / 会话切换元事件
    if (kind.includes('branch') || kind === 'session_fork' || kind === 'session_switch') {
      const id = textValue(outer.session_node_id) ?? textValue(outer.branch_id) ?? textValue(outer.id)
      if (id) {
        newBranches.push({
          id,
          parent: textValue(outer.parent_id),
          label: textValue(outer.label) ?? textValue(outer.tag) ?? id,
          at: event.at,
          snapshot: textValue(outer.snapshot_id),
        })
      }
      continue
    }

    // 5. 预算与中断、运行时错误：仅这三类生成自然中文 notice 块
    if (kind === 'budget_exceeded') {
      changed.budgetHit = true
      finalizeAllSlots()
      const spent = numeric(outer.spent_usd) ?? numeric(outer.total_usd)
      if (spent !== undefined) changed.spent = spent
      setBlock({
        id: `event:${event.seq}`,
        kind: 'notice',
        at: event.at,
        label: STREAM_LABELS.budgetExceeded,
        text: textValue(outer.reason) ?? textValue(outer.text) ?? textValue(outer.message) ?? '',
        live: false,
        failed: true,
      })
      continue
    }

    if (kind.includes('budget')) {
      changed.budgetHit = !kind.includes('replenish') && !kind.includes('update') && !kind.includes('resume')
      const spent = numeric(outer.spent_usd) ?? numeric(outer.total_usd)
      if (spent !== undefined) changed.spent = spent
      continue
    }

    if (kind === 'agent_interrupted') {
      finalizeAllSlots()
      setBlock({
        id: `event:${event.seq}`,
        kind: 'notice',
        at: event.at,
        label: STREAM_LABELS.interrupted,
        text: textValue(outer.reason) ?? textValue(outer.text) ?? textValue(outer.message) ?? '',
        live: false,
        failed: false,
      })
      continue
    }

    if (kind === 'runtime_error') {
      finalizeAllSlots()
      const serial = extractSerial(outer)
      const detail = textValue(outer.error) ?? textValue(outer.text) ?? textValue(outer.message) ?? textValue(outer.reason) ?? ''
      setBlock({
        id: `event:${event.seq}`,
        kind: 'notice',
        at: event.at,
        label: STREAM_LABELS.runtimeError,
        text: detail,
        live: false,
        failed: true,
        serial,
      })
      continue
    }

    // 6. 后端 exec.* 事件
    if (kind === 'exec' || kind.startsWith('exec_')) {
      const execId = textValue(outer.exec_id) ?? textValue(outer.id)
      if (!execId) continue
      const argv = Array.isArray(outer.argv) ? outer.argv.map(String).join(' ') : undefined
      const node = textValue(outer.node)
      const command =
        textValue(outer.command) ??
        (argv && node && !argv.startsWith('sbx exec ') ? `sbx exec ${node} -- ${argv}` : argv)
      const output = textValue(outer.output) ?? textValue(outer.delta) ?? textValue(outer.text) ?? textValue(outer.preview)
      const exit = numeric(outer.exit_code) ?? numeric(outer.exit)
      const elapsed = numeric(outer.duration_ms) ?? numeric(outer.elapsed_ms)
      const failed = kind.includes('error') || outer.isError === true
      const appendOutput = kind.includes('output') || kind.includes('log')
      const ended = failed || exit !== undefined || kind.includes('exit') || kind.includes('finish')

      upsertExec(event, {
        source: 'backend',
        rawId: execId,
        execId,
        command,
        node,
        output,
        appendOutput,
        exit,
        elapsed,
        serial: extractSerial(outer),
        live: !ended,
        liveLog: outer.live_log === true,
        failed,
        truncated: outer.truncated === true,
      })
      continue
    }

    // 6b. 上下文压缩事件（手动 /compact 与自动压缩）
    if (kind === 'compaction_started') {
      finalizeAllSlots()
      if (!ctx.isHistorical) {
        changed.compacting = true
        changed.compactingAuto = outer.auto === true
      }
      continue
    }
    if (kind === 'compaction_finished') {
      finalizeAllSlots()
      if (!ctx.isHistorical) {
        changed.compacting = false
        changed.compactingAuto = false
      }
      const tokensBefore = numeric(outer.tokens_before) ?? numeric(outer.tokensBefore)
      const isAuto = outer.auto === true
      const prefix = isAuto ? '系统已自动压缩上下文' : '已压缩当前会话上下文'
      const detail = tokensBefore ? `${prefix}（压缩前约 ${tokensBefore.toLocaleString()} tokens）` : prefix
      setBlock({
        id: `event:${event.seq}`,
        kind: 'notice',
        at: event.at,
        label: STREAM_LABELS.compacted,
        text: detail,
        live: false,
        failed: false,
      })
      continue
    }
    if (kind === 'compaction_failed') {
      finalizeAllSlots()
      if (!ctx.isHistorical) {
        changed.compacting = false
        changed.compactingAuto = false
      }
      setBlock({
        id: `event:${event.seq}`,
        kind: 'notice',
        at: event.at,
        label: STREAM_LABELS.compactionFailed,
        text: textValue(outer.error) ?? textValue(outer.text) ?? '压缩过程中发生错误',
        live: false,
        failed: true,
      })
      continue
    }

    // 7. 用户消息事件
    if (kind.startsWith('user_') || kind === 'prompt' || kind === 'steer' || kind === 'follow_up') {
      finalizeAllSlots()
      runtime.streamedInMessage = false
      const text = textValue(outer.text) ?? textValue(outer.content) ?? textValue(outer.message) ?? ''
      const attachments = Array.isArray(outer.attachment_ids)
        ? outer.attachment_ids.filter((id): id is string => typeof id === 'string' && /^[a-f0-9]{24}$/.test(id))
        : undefined
      if (!text && (!attachments || attachments.length === 0)) continue
      const label =
        kind === 'steer'
          ? STREAM_LABELS.userSteer
          : kind === 'follow_up'
            ? STREAM_LABELS.userFollowUp
            : STREAM_LABELS.user
      setBlock({
        id: `event:${event.seq}`,
        kind: 'message',
        at: event.at,
        text,
        live: false,
        label,
        role: 'user',
        attachments: attachments?.length ? attachments : undefined,
      })
      continue
    }

    // 8. agent_done 收口
    if (kind === 'agent_done') {
      finalizeAllSlots()
      runtime.streamedInMessage = false
      runtime.currentMessageId = undefined
      continue
    }

    // 9. agent_raw：显式按 Pi / Claude 协议解包，绝不平铺合并外层字段
    if (kind === 'agent_raw') {
      const rawType = eventName(textValue(outer.type) ?? '')
      if (!rawType) continue

      // Pi 自动上下文压缩状态帧
      if (rawType === 'auto_compaction_start') {
        finalizeAllSlots()
        if (!ctx.isHistorical) {
          changed.compacting = true
          changed.compactingAuto = true
        }
        continue
      }
      if (rawType === 'auto_compaction_end') {
        finalizeAllSlots()
        if (!ctx.isHistorical) {
          changed.compacting = false
          changed.compactingAuto = false
        }
        const resultObj = object(outer.result)
        const tokensBefore = numeric(resultObj.tokensBefore) ?? numeric(outer.tokensBefore)
        const errMsg = textValue(outer.errorMessage) ?? textValue(outer.error)
        const aborted = outer.aborted === true
        if (errMsg) {
          setBlock({
            id: `event:${event.seq}`,
            kind: 'notice',
            at: event.at,
            label: STREAM_LABELS.compactionFailed,
            text: errMsg,
            live: false,
            failed: true,
          })
        } else if (!aborted) {
          const detail = tokensBefore
            ? `系统已自动压缩上下文（压缩前约 ${tokensBefore.toLocaleString()} tokens）`
            : '系统已自动压缩上下文'
          setBlock({
            id: `event:${event.seq}`,
            kind: 'notice',
            at: event.at,
            label: STREAM_LABELS.compacted,
            text: detail,
            live: false,
            failed: false,
          })
        }
        continue
      }

      // 显式忽略协议内部控制帧
      if (ignoredAgentRawTypes.has(rawType)) {
        continue
      }

      // 忽略显式非助手角色
      const outerRole = textValue(outer.role)?.toLowerCase()
      if (outerRole && ignoredRoles.has(outerRole)) {
        continue
      }

      // 9a. Pi: message_start -> 重置当前消息槽位，绝不建块
      if (rawType === 'message_start') {
        finalizeAllSlots()
        runtime.streamedInMessage = false
        continue
      }

      // 9b. Pi: message_update -> 仅读取 assistantMessageEvent，绝不读取 outer.message.content
      if (rawType === 'message_update') {
        const ame = object(outer.assistantMessageEvent)
        if (ame === emptyObject) continue
        const ameType = eventName(textValue(ame.type) ?? '')
        if (!ameType || ignoredAgentRawTypes.has(ameType)) continue

        const contentIndex = numeric(ame.contentIndex) ?? numeric(ame.index) ?? 0
        if (ameType === 'thinking_start') {
          runtime.pendingSlots.set(contentIndex, 'thinking')
          continue
        }
        if (ameType === 'text_start') {
          runtime.pendingSlots.set(contentIndex, 'message')
          continue
        }
        if (ameType === 'thinking_delta') {
          const delta = textValue(ame.delta)
          if (delta) appendStreamDelta(event, contentIndex, 'thinking', delta)
          continue
        }
        if (ameType === 'text_delta') {
          const delta = textValue(ame.delta)
          if (delta) appendStreamDelta(event, contentIndex, 'message', delta)
          continue
        }
        if (ameType === 'thinking_end' || ameType === 'text_end') {
          finalizeSlot(contentIndex)
          continue
        }
        continue
      }

      // 9c. Pi: message_end -> 收口并提取 usage；仅当非流式从未收到 delta 时才一次性落块
      if (rawType === 'message_end') {
        const msg = object(outer.message)
        const role = textValue(msg.role)?.toLowerCase()
        if (role && ignoredRoles.has(role)) continue

        const usageTokens = extractUsageTokens(object(msg.usage))
        if (usageTokens !== undefined) changed.contextUsed = usageTokens

        const hadStreamed = runtime.streamedInMessage
        finalizeAllSlots()
        runtime.streamedInMessage = false
        if (!hadStreamed && msg !== emptyObject) {
          emitStaticContent(event, msg.content)
        }
        continue
      }

      // 9d. Pi: tool_execution_start / update / end -> 与后端 exec.* 去重
      if (rawType.startsWith('tool_execution_')) {
        const toolCallId = textValue(outer.toolCallId) ?? textValue(outer.id)
        if (!toolCallId) continue
        const toolName = textValue(outer.toolName)
        const args = object(outer.args)
        const command =
          textValue(args.command) ??
          textValue(args.cmd) ??
          textValue(outer.command) ??
          (toolName ? `${toolName}${textValue(args.path) ? ` ${textValue(args.path)}` : ''}` : undefined)
        const output =
          rawType === 'tool_execution_update'
            ? extractToolText(outer.partialResult) ?? textValue(outer.delta)
            : rawType === 'tool_execution_end'
              ? extractToolText(outer.result)
              : undefined
        const ended = rawType === 'tool_execution_end'
        const failed = outer.isError === true

        upsertExec(event, {
          source: 'pi_tool',
          rawId: toolCallId,
          command,
          toolName,
          output,
          appendOutput: false,
          live: !ended,
          failed,
        })
        continue
      }

      // 9e. Claude: stream_event (--include-partial-messages)
      if (rawType === 'stream_event') {
        const ev = object(outer.event)
        if (ev === emptyObject) continue
        const evType = eventName(textValue(ev.type) ?? '')
        if (!evType || ignoredAgentRawTypes.has(evType)) continue

        if (evType === 'message_start') {
          finalizeAllSlots()
          runtime.streamedInMessage = false
          const msg = object(ev.message)
          runtime.currentMessageId = textValue(msg.id)
          const usageTokens = extractUsageTokens(object(msg.usage))
          if (usageTokens !== undefined) changed.contextUsed = usageTokens
          continue
        }

        if (evType === 'content_block_start') {
          const idx = numeric(ev.index) ?? 0
          const cb = object(ev.content_block)
          const cbType = eventName(textValue(cb.type) ?? '')
          if (cbType === 'thinking') runtime.pendingSlots.set(idx, 'thinking')
          else if (cbType === 'text') runtime.pendingSlots.set(idx, 'message')
          // 绝不在 content_block_start 创建空块，且忽略 tool_use 等非文本块
          continue
        }

        if (evType === 'content_block_delta') {
          const idx = numeric(ev.index) ?? 0
          const delta = object(ev.delta)
          const dType = eventName(textValue(delta.type) ?? '')
          if (!dType || ignoredAgentRawTypes.has(dType)) continue
          if (dType === 'thinking_delta') {
            const text = textValue(delta.thinking) ?? textValue(delta.delta)
            if (text) appendStreamDelta(event, idx, 'thinking', text)
          } else if (dType === 'text_delta') {
            const text = textValue(delta.text) ?? textValue(delta.delta)
            if (text) appendStreamDelta(event, idx, 'message', text)
          }
          continue
        }

        if (evType === 'content_block_stop') {
          const idx = numeric(ev.index) ?? 0
          finalizeSlot(idx)
          continue
        }

        if (evType === 'message_delta') {
          const usageTokens = extractUsageTokens(object(ev.usage))
          if (usageTokens !== undefined) changed.contextUsed = usageTokens
          continue
        }

        if (evType === 'message_stop') {
          if (runtime.currentMessageId && runtime.streamedInMessage) {
            runtime.seenMessageIds.add(runtime.currentMessageId)
          }
          finalizeAllSlots()
          runtime.currentMessageId = undefined
          runtime.streamedInMessage = false
          continue
        }
        continue
      }

      // 9f. Claude: 完整 assistant 快照 -> 按 message.id 去重，避免与 stream_event 重复
      if (rawType === 'assistant') {
        const msg = object(outer.message)
        if (msg === emptyObject) continue
        const role = textValue(msg.role)?.toLowerCase()
        if (role && ignoredRoles.has(role)) continue

        const usageTokens = extractUsageTokens(object(msg.usage))
        if (usageTokens !== undefined) changed.contextUsed = usageTokens

        const msgId = textValue(msg.id)
        if (msgId && runtime.seenMessageIds.has(msgId)) {
          finalizeAllSlots()
          runtime.streamedInMessage = false
          continue
        }
        if (runtime.streamedInMessage) {
          if (msgId) runtime.seenMessageIds.add(msgId)
          finalizeAllSlots()
          runtime.streamedInMessage = false
          continue
        }

        finalizeAllSlots()
        emitStaticContent(event, msg.content)
        if (msgId) runtime.seenMessageIds.add(msgId)
        continue
      }

      // 9g. Claude: result 帧 -> 仅提取费用/usage，不生成杂项块
      if (rawType === 'result') {
        const totalCost = numeric(outer.total_cost_usd) ?? numeric(outer.cost_usd)
        if (totalCost !== undefined) changed.spent = totalCost
        const usageTokens = extractUsageTokens(object(outer.usage))
        if (usageTokens !== undefined) changed.contextUsed = usageTokens
        finalizeAllSlots()
        runtime.streamedInMessage = false
        continue
      }

      // 其他未知 agent_raw 帧一律忽略，防止杂项污染对话流
      continue
    }

    // 10. 其他直出助手消息帧（兼容非 agent_raw 的精简测试事件）
    if (kind === 'message' || kind === 'assistant') {
      const role = textValue(outer.role)?.toLowerCase()
      if (role && ignoredRoles.has(role)) continue
      const text = textValue(outer.text) ?? textValue(outer.content)
      if (!text) continue
      finalizeAllSlots()
      setBlock({
        id: `event:${event.seq}`,
        kind: 'message',
        at: event.at,
        text,
        live: false,
        label: STREAM_LABELS.assistant,
        role: 'assistant',
      })
      continue
    }
  }

  for (const id of previewsToClip) {
    const block = blocks.get(id)
    if (block && block.text.length > maxPreview) {
      blocks.set(id, { ...block, text: block.text.slice(-maxPreview) })
    }
  }
}

function mergeExecBlock(older: Block, newer: Block): Block {
  const combinedText = older.text && newer.text && !newer.text.includes(older.text)
    ? `${older.text}${newer.text}`.slice(-maxPreview)
    : newer.text || older.text
  return {
    ...older,
    ...newer,
    at: older.at || newer.at,
    label: newer.label || older.label,
    execId: newer.execId ?? older.execId,
    liveLog: newer.liveLog || older.liveLog,
    exit: newer.exit ?? older.exit,
    elapsed: newer.elapsed ?? older.elapsed,
    serial: newer.serial ?? older.serial,
    failed: newer.failed || older.failed,
    truncated: newer.truncated || older.truncated,
    text: combinedText,
  }
}

export function createFeed() {
  return createStore<FeedState>(() => ({
    ids: [] as readonly string[],
    blocks: new Map<string, Block>(),
    branches: [] as readonly Branch[],
    telemetry: emptyTelemetry,
    connection: 'connecting' as Connection,
    connectionError: '',
    state: undefined,
    spent: undefined,
    taskUpdate: undefined,
    snapshotsVersion: 0,
    filesVersion: 0,
    deliverablesVersion: 0,
    reportsVersion: 0,
    contextUsed: undefined,
    compacting: false,
    compactingAuto: false,
    checkpointError: '',
    budgetHit: false,
    oldestSeq: null,
    latestSeq: 0,
    hasOlder: false,
    loadingInitial: true,
    loadingOlder: false,
    loadOlder: async () => {},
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
  let queueBytes = 0
  let retries = 0
  let replaying = false
  let olderInFlight = false
  const liveRuntime = createReducerRuntime()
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
      node_pss_bytes: Object.fromEntries(
        Object.entries(object(data.node_pss_bytes)).map(([name, value]) => [name, numeric(value) ?? null]),
      ),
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
    queueBytes = 0

    const valid: WireEvent[] = []
    for (const ev of batch) {
      if (ev.seq <= seq) continue
      seq = ev.seq
      valid.push(ev)
    }
    if (valid.length === 0) return

    const current = feed.getState()
    const blocks = new Map(current.blocks)
    const changed: Partial<FeedState> = { latestSeq: Math.max(current.latestSeq, seq) }
    if (current.oldestSeq === null && valid[0]) {
      changed.oldestSeq = valid[0].seq
    }
    const newIds: string[] = []
    const newBranches: Branch[] = []
    const previewsToClip = new Set<string>()

    applyEvents(valid, liveRuntime, {
      blocks,
      newIds,
      newBranches,
      previewsToClip,
      changed,
      baseState: current,
      stageTelemetry,
    })

    if (newIds.length) changed.ids = [...current.ids, ...newIds]
    if (newBranches.length) changed.branches = [...current.branches, ...newBranches]
    feed.setState(changed)
  }

  let flushTimer: number | undefined
  function scheduleFlush(immediate: boolean) {
    if (immediate) {
      if (flushTimer !== undefined) {
        clearTimeout(flushTimer)
        flushTimer = undefined
      }
      if (frame === undefined) frame = requestAnimationFrame(flush)
      return
    }
    if (frame !== undefined || flushTimer !== undefined) return
    flushTimer = window.setTimeout(() => {
      flushTimer = undefined
      if (!closed && frame === undefined) frame = requestAnimationFrame(flush)
    }, 50)
  }

  function push(event: WireEvent, size = 0) {
    if (event.task_id !== taskId || !Number.isSafeInteger(event.seq) || event.seq <= (queue.at(-1)?.seq ?? seq)) return
    queue.push(event)
    queueBytes += size
    // 仅纯流式增量做 50ms 合并节流（~20 FPS），状态变更/用户消息/结束事件立即渲染
    const immediate = event.kind !== 'agent.raw' || queue.length >= 64
    scheduleFlush(immediate)
  }

  function scheduleReconnect() {
    if (closed || retryTimer !== undefined) return
    retryTimer = window.setTimeout(() => {
      retryTimer = undefined
      if (queue.length) {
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
        const response = await request(taskPath(taskId, `events?since_seq=${cursor}&limit=${pageLimit}`), {
          signal: abort.signal,
        })
        const hasMore = response.headers.get('X-Sbox-Has-More')
        const payload = await response.text()
        const size = utf8Bytes(payload)
        const events = JSON.parse(payload) as WireEvent[]
        const last = events.at(-1)
        if (!last || closed) break
        if (last.seq <= cursor) throw new Error('事件回放游标未推进')
        if (queue.length && (queue.length + events.length > maximumPending || queueBytes + size > maximumPendingBytes)) {
          await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
          if (closed) break
        }
        for (const event of events) push(event)
        queueBytes += size
        cursor = last.seq
        if (hasMore === null ? events.length < 128 : hasMore !== 'true') break
      }
    } catch (error) {
      if (closed) return
      if (error instanceof ApiError && error.status === 401) {
        feed.setState({ connection: 'unauthorized' })
        onLogin()
      } else {
        feed.setState({ connectionError: errorMessage(error) })
      }
    } finally {
      replaying = false
    }
  }

  async function loadOlder(): Promise<void> {
    if (closed || olderInFlight) return
    const state = feed.getState()
    if (!state.hasOlder || state.oldestSeq === null || state.oldestSeq <= 1) return

    olderInFlight = true
    feed.setState({ loadingOlder: true })
    try {
      const response = await request(
        taskPath(taskId, `events?before_seq=${state.oldestSeq}&limit=${pageLimit}`),
        { signal: abort.signal },
      )
      if (closed) return
      const hasMoreHeader = response.headers.get('X-Sbox-Has-More')
      const oldestHeader = parseHeaderInt(response.headers.get('X-Sbox-Oldest-Seq'))
      const events = (await response.json()) as WireEvent[]
      const filtered = events.filter((ev) => ev.task_id === taskId && ev.seq < state.oldestSeq!)

      if (filtered.length === 0) {
        feed.setState({ hasOlder: false, loadingOlder: false })
        return
      }

      // 独立归约该历史分页，避免干扰实时尾部流的 runtime 状态
      const pageBlocks = new Map<string, Block>()
      const pageIds: string[] = []
      const pageBranches: Branch[] = []
      const pageClips = new Set<string>()
      const pageChanged: Partial<FeedState> = {}
      const pageRuntime = createReducerRuntime()

      applyEvents(filtered, pageRuntime, {
        blocks: pageBlocks,
        newIds: pageIds,
        newBranches: pageBranches,
        previewsToClip: pageClips,
        changed: pageChanged,
        baseState: feed.getState(),
        isHistorical: true,
      })

      // 将历史分页有序前置合并到当前最新 state（合并跨页的同 exec_id 块）
      const latest = feed.getState()
      const mergedBlocks = new Map(latest.blocks)
      const prependedIds: string[] = []

      for (let i = 0; i < pageIds.length; i++) {
        const id = pageIds[i]!
        const olderBlock = pageBlocks.get(id)
        if (!olderBlock) continue
        // 若旧页最后一个流式分片与当前页第一个流式分片同属一条未闭合的助手消息/思考块，无缝拼接
        if (i === pageIds.length - 1 && latest.ids.length > 0 && id.startsWith('stream:')) {
          const firstCurrentId = latest.ids[0]!
          const firstCurrent = mergedBlocks.get(firstCurrentId)
          if (
            firstCurrent &&
            firstCurrentId.startsWith('stream:') &&
            firstCurrent.kind === olderBlock.kind &&
            firstCurrent.role === olderBlock.role &&
            (olderBlock.kind === 'thinking' || olderBlock.role === 'assistant')
          ) {
            mergedBlocks.set(firstCurrentId, {
              ...firstCurrent,
              at: olderBlock.at || firstCurrent.at,
              text: olderBlock.text + firstCurrent.text,
            })
            continue
          }
        }
        const existing = mergedBlocks.get(id)
        if (existing) {
          if (olderBlock.kind === 'exec' && existing.kind === 'exec') {
            mergedBlocks.set(id, mergeExecBlock(olderBlock, existing))
          }
          // 同 ID 已存在于较新页，不重复插入 ID
        } else {
          mergedBlocks.set(id, olderBlock)
          prependedIds.push(id)
        }
      }

      const existingBranchIds = new Set(latest.branches.map((b) => b.id))
      const prependedBranches = pageBranches.filter((b) => !existingBranchIds.has(b.id))
      const firstSeq = filtered[0]!.seq
      const nextOldest = oldestHeader !== null && oldestHeader > 0 ? Math.min(oldestHeader, firstSeq) : firstSeq
      const nextHasOlder = hasMoreHeader !== null ? hasMoreHeader === 'true' : nextOldest > 1 && filtered.length >= pageLimit

      feed.setState({
        ids: prependedIds.length ? [...prependedIds, ...latest.ids] : latest.ids,
        blocks: mergedBlocks,
        branches: prependedBranches.length ? [...prependedBranches, ...latest.branches] : latest.branches,
        oldestSeq: nextOldest,
        hasOlder: nextHasOlder,
        loadingOlder: false,
      })
    } catch (error) {
      if (closed) return
      if (error instanceof ApiError && error.status === 401) {
        feed.setState({ connection: 'unauthorized', loadingOlder: false })
        onLogin()
      } else {
        feed.setState({ connectionError: errorMessage(error), loadingOlder: false })
      }
    } finally {
      olderInFlight = false
    }
  }

  function open() {
    if (closed) return
    const channel = webSocket(taskPath(taskId, `stream?format=batch-v1&since_seq=${seq}`))
    socket = channel
    let saturated = false
    const stopAtPrefix = () => {
      saturated = true
      channel.close(1000, 'replay after backpressure')
    }
    channel.onopen = () => {
      retries = 0
      feed.setState({ connection: 'live', connectionError: '' })
    }
    channel.onmessage = (message) => {
      if (closed || saturated) return
      try {
        if (typeof message.data !== 'string') throw new Error('收到无效的事件帧类型')
        const size = utf8Bytes(message.data)
        const batched = message.data.startsWith('[')
        if (!batched && queue.length && queueBytes + size > maximumPendingBytes) {
          stopAtPrefix()
          return
        }
        const value = JSON.parse(message.data) as WireEvent | WireEvent[]
        if (!Array.isArray(value) && value.seq === 0 && value.kind === 'telemetry' && value.task_id === taskId) {
          stageTelemetry(object(value.data))
          return
        }
        if (Array.isArray(value)) {
          if (!value.length || value.length > 128) throw new Error('收到无效的批量事件长度')
          if (queue.length + value.length <= maximumPending && queueBytes + size <= maximumPendingBytes) {
            for (const event of value) push(event)
            queueBytes += size
          } else {
            const costs = value.map((event) => utf8Bytes(JSON.stringify(event)) + 1)
            const extra = Math.max(0, size - costs.reduce((a, b) => a + b, 0))
            for (const [i, event] of value.entries()) {
              const cost = costs[i]! + (i === 0 ? extra : 0)
              if (queue.length >= maximumPending || (queue.length && queueBytes + cost > maximumPendingBytes)) {
                stopAtPrefix()
                return
              }
              push(event, cost)
            }
          }
        } else {
          push(value, size)
        }
        if (queue.length >= maximumPending || queueBytes >= maximumPendingBytes) stopAtPrefix()
      } catch (error) {
        saturated = true
        feed.setState({ connectionError: errorMessage(error) })
        channel.close(4002, 'invalid event frame')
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

  async function bootstrap() {
    feed.setState({ loadingInitial: true, loadOlder })
    try {
      const response = await request(taskPath(taskId, `events?tail=1&limit=${pageLimit}`), {
        signal: abort.signal,
      })
      if (closed) return

      const hasMoreHeader = response.headers.get('X-Sbox-Has-More')
      const oldestHeader = parseHeaderInt(response.headers.get('X-Sbox-Oldest-Seq'))
      const latestHeader = parseHeaderInt(response.headers.get('X-Sbox-Latest-Seq'))
      const events = (await response.json()) as WireEvent[]
      const taskEvents = events.filter((ev) => ev.task_id === taskId)

      const current = feed.getState()
      const blocks = new Map<string, Block>()
      const newIds: string[] = []
      const newBranches: Branch[] = []
      const previewsToClip = new Set<string>()
      const changed: Partial<FeedState> = { loadingInitial: false }

      if (taskEvents.length > 0) {
        applyEvents(taskEvents, liveRuntime, {
          blocks,
          newIds,
          newBranches,
          previewsToClip,
          changed,
          baseState: current,
          stageTelemetry,
        })
        if (changed.state && changed.state !== 'RUNNING') {
          for (const [bid, blk] of blocks.entries()) {
            if (blk.live) blocks.set(bid, { ...blk, live: false })
          }
          liveRuntime.activeBlocks.clear()
          liveRuntime.pendingSlots.clear()
        }
        const firstSeq = taskEvents[0]!.seq
        const lastSeq = taskEvents.at(-1)!.seq
        seq = Math.max(lastSeq, latestHeader ?? lastSeq)
        const oldest = oldestHeader ?? firstSeq
        // 兼容旧后端（不支持 tail=1 且未返回 X-Sbox-Oldest-Seq 时，若返回了从 1 开始的旧页，则 hasOlder 为 false，由 WS 续接）
        const hasOlder =
          hasMoreHeader !== null
            ? hasMoreHeader === 'true' && oldest > 1
            : oldest > 1
        changed.ids = newIds
        changed.blocks = blocks
        changed.branches = newBranches
        changed.oldestSeq = oldest
        changed.latestSeq = seq
        changed.hasOlder = hasOlder
      } else {
        seq = latestHeader ?? 0
        changed.oldestSeq = oldestHeader !== null && oldestHeader > 0 ? oldestHeader : null
        changed.latestSeq = seq
        changed.hasOlder = false
      }

      feed.setState(changed)
    } catch (error) {
      if (closed) return
      if (error instanceof ApiError && error.status === 401) {
        feed.setState({ connection: 'unauthorized', loadingInitial: false })
        onLogin()
        return
      }
      // 优雅降级：若初始 HTTP tail 拉取失败，仍尝试建立 WS 连接
      feed.setState({ connectionError: errorMessage(error), loadingInitial: false })
    }

    if (!closed) open()
  }

  void bootstrap()

  return () => {
    closed = true
    abort.abort()
    socket?.close()
    if (retryTimer !== undefined) clearTimeout(retryTimer)
    if (telemetryTimer !== undefined) clearTimeout(telemetryTimer)
    if (frame !== undefined) cancelAnimationFrame(frame)
    if (flushTimer !== undefined) clearTimeout(flushTimer)
    queue = []
    queueBytes = 0
  }
}
