export const networks = ['offline', 'lab-mesh', 'pull-only', 'audited'] as const
export const engines = ['pi', 'claude'] as const
export const levels = ['L1', 'L2', 'L3'] as const
export const defaultTokenLimit = 1_000_000
export const maxTokenLimit = 1_000_000_000_000
export const maxUsdLimit = 1_000_000
export type Network = (typeof networks)[number]
export type Engine = (typeof engines)[number]
export type Level = (typeof levels)[number]
export type Node = { name: string; level: Level; source_read_only?: boolean; state: string; pss_bytes?: number | null }
export type TaskConfig = { name: string; engine: Engine; network: Network; budget_usd?: number; token_limit?: number }
export type Task = TaskConfig & {
  id: string
  model_id?: string
  thinking_level?: string
  role?: 'master' | 'worker'
  state: 'QUEUED' | 'IDLE' | 'RUNNING' | 'INTERRUPTING' | 'PAUSED' | 'FAILED'
  snapshot_id?: string
  spent_usd?: number
  used_tokens?: number
  estimated_tokens?: number
  reserved_usd?: number
  blocked_reservation?: { tokens: number; usd?: number }
  reserved_tokens?: number
  nodes: Node[]
}
export type Snapshot = {
  id: string
  tag: string
  at?: string
  created_at?: string
  session_node_id?: string
  parent_id?: string
}
export type WireEvent = {
  seq: number
  task_id: string
  kind: string
  at: string
  data: Record<string, unknown> | null
}

export class ApiError extends Error {
  constructor(readonly status: number, message: string) {
    super(message)
    this.name = 'ApiError'
  }
}

export const errorMessage = (error: unknown) => error instanceof Error ? error.message : String(error)

export function taskPath(task: string, resource = '') {
  return `/tasks/${encodeURIComponent(task)}${resource ? `/${resource}` : ''}`
}

export function webSocket(path: string) {
  const url = new URL(`/api/v1${path}`, location.origin)
  url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
  return new WebSocket(url)
}

export async function request(path: string, options: RequestInit = {}): Promise<Response> {
  const response = await fetch(`/api/v1${path}`, { credentials: 'same-origin', ...options })
  if (response.ok) return response
  let message = response.statusText || `HTTP ${response.status}`
  if (response.headers.get('content-type')?.includes('application/json')) {
    try {
      const payload: unknown = await response.json()
      if (payload && typeof payload === 'object' && 'error' in payload && typeof payload.error === 'string') {
        message = payload.error
      }
    } catch {
      // 忽略截断或非法的错误响应体，回退到 HTTP 状态描述
    }
  }
  throw new ApiError(response.status, message)
}

export async function json<T>(path: string, options?: RequestInit): Promise<T> {
  const response = await request(path, options)
  return response.json() as Promise<T>
}

export function write(path: string, body?: unknown, method: 'POST' | 'PATCH' = 'POST') {
  return request(path, {
    method,
    headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
    body: body === undefined ? undefined : JSON.stringify(body),
  })
}

export const money = (amount: number) => `$${amount.toFixed(2)}`
export const bytes = (amount?: number | null) => {
  if (amount == null) return '—'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  const level = amount > 0 ? Math.min(units.length - 1, Math.floor(Math.log(amount) / Math.log(1024))) : 0
  return `${Number((amount / 1024 ** level).toFixed(1))} ${units[level]}`
}

const eventTime = new Intl.DateTimeFormat(undefined, { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false })
export function clock(at?: string) {
  if (!at) return '—'
  const date = new Date(at)
  return Number.isNaN(date.getTime()) ? '—' : eventTime.format(date)
}

/**
 * 格式化 Token 数量：12400 → "12.4K"，1000000 → "1M"，0 → "0"。
 */
export function formatTokens(n?: number | null): string {
  if (n == null || !Number.isFinite(n)) return '0'
  const abs = Math.abs(n)
  const sign = n < 0 ? '-' : ''
  const strip = (val: number, decimals: number) => Number(val.toFixed(decimals)).toString()
  if (abs >= 1_000_000_000) return `${sign}${strip(abs / 1_000_000_000, abs >= 100_000_000_000 ? 0 : 1)}B`
  if (abs >= 1_000_000) return `${sign}${strip(abs / 1_000_000, abs >= 100_000_000 ? 0 : 1)}M`
  if (abs >= 1_000) return `${sign}${strip(abs / 1_000, abs >= 100_000 ? 0 : 1)}K`
  return `${sign}${Math.round(abs)}`
}

/**
 * 将底层纳美元/token（nUSD / token）转为人类可读的 USD / 1M tokens 字符串。
 * `< 0` 或非有限值返回空字符串 `""`。
 */
export function nUsdToPerMillion(nusd: number): string {
  if (!Number.isFinite(nusd) || nusd < 0) return ''
  const perMillion = nusd / 1000
  return Number(perMillion.toFixed(4)).toString()
}

/**
 * 将 USD / 1M tokens 输入字符串转为底层纳美元/token（nUSD / token）。
 * 空串返回 `-1`，否则 `Math.round(Number(v) * 1000)`。
 */
export function perMillionToNUsd(usdPerMillion: string): number {
  const trimmed = usdPerMillion.trim()
  if (!trimmed) return -1
  const parsed = Number(trimmed)
  if (!Number.isFinite(parsed) || parsed < 0) return -1
  return Math.round(parsed * 1000)
}

/**
 * 判断任务是否为主控（Master）任务。
 */
export function isMasterTask(task?: Pick<Task, 'id' | 'role'>): boolean {
  return task?.id === 'master' || task?.role === 'master'
}
