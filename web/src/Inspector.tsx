import {
  Activity,
  Camera,
  Cpu,
  HardDrive,
  Infinity as InfinityIcon,
  LockKeyhole,
  MemoryStick,
  PowerOff,
  RotateCcw,
  Server,
  ShieldCheck,
} from 'lucide-react'
import { memo, useContext, useState } from 'react'
import { useStore } from 'zustand'
import {
  bytes,
  formatTokens,
  isMasterTask,
  maxTokenLimit,
  maxUsdLimit,
  money,
} from './api'
import type { Engine, Network, Node, Task } from './api'
import { Badge, ProgressBar, Tooltip } from './components/ui'
import { DollarBudgets } from './Controls'
import { engineLabel, networkLabel, nodeStateLabel, taskStateLabel } from './i18n'
import type { Feed } from './stream'

const BUDGET_PRESETS = [
  { label: '无限制', value: 0 },
  { label: '200K', value: 200_000 },
  { label: '1M', value: 1_000_000 },
  { label: '5M', value: 5_000_000 },
] as const

function valueWithLimit(value: number | null, limit: number | null): string {
  if (value == null && limit == null) return '—'
  return `${bytes(value)} / ${bytes(limit)}`
}

const NodeItem = memo(function NodeItem({
  item,
  ip,
  feed,
  onOpenTerminal,
}: {
  item: Node
  ip?: string
  feed: Feed
  onOpenTerminal: (name: string) => void
}) {
  const pss = useStore(feed, (state) =>
    Object.hasOwn(state.telemetry.node_pss_bytes, item.name)
      ? state.telemetry.node_pss_bytes[item.name]
      : item.pss_bytes,
  )
  const ok = /^(READY|RUNNING|ACTIVE|ONLINE)$/i.test(item.state)
  const bad = /^(FAILED|CRASHED|STOPPED|OFFLINE|UNAVAILABLE)$/i.test(item.state)

  return (
    <button
      type="button"
      onClick={() => onOpenTerminal(item.name)}
      className="flex w-full items-center justify-between gap-2 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-canvas)] px-2.5 py-2 text-left transition-colors hover:border-[var(--border-strong)] hover:bg-[var(--bg-surface-2)]"
      title={`点击打开 ${item.name} 终端`}
    >
      <div className="min-w-0 flex-1">
        <div className="flex items-center gap-1.5">
          <Server size={13} className="shrink-0 text-[var(--accent-indigo)]" />
          <span className="truncate text-[12.5px] font-medium text-[var(--text-primary)]">{item.name}</span>
          <Badge size="xs" tone="muted">
            {item.level}
          </Badge>
          {item.source_read_only && (
            <Tooltip content="/workspace/src 只读挂载">
              <LockKeyhole size={11} className="text-[var(--text-muted)]" />
            </Tooltip>
          )}
        </div>
        <div className="numeric mt-0.5 flex items-center gap-2 text-[11px] text-[var(--text-secondary)]">
          {ip && <span className="text-[var(--accent-indigo)]">{ip}</span>}
          <span>内存 {bytes(pss)}</span>
        </div>
      </div>
      <Tooltip content={nodeStateLabel(item.state)} placement="left">
        <span className={`status-dot ${ok ? 'ok' : bad ? 'danger' : 'warn'}`} />
      </Tooltip>
    </button>
  )
})

export function Inspector({
  task,
  feed,
  meshIPs,
  pending,
  checkpointReason,
  onConfig,
  onOpenTerminal,
  onRelease,
  onOpenSnapshot,
  onOpenRestore,
}: {
  task?: Task
  feed: Feed
  meshIPs: readonly string[]
  pending: boolean
  checkpointReason?: string
  onConfig: (config: { network?: Network; engine?: Engine; budget_usd?: number; token_limit?: number }) => void
  onOpenTerminal: (nodeName: string) => void
  onRelease: () => void
  onOpenSnapshot: () => void
  onOpenRestore: () => void
}) {
  const telemetry = useStore(feed, (s) => s.telemetry)
  const liveState = useStore(feed, (s) => s.state) ?? task?.state
  const liveSpent = useStore(feed, (s) => s.spent)
  const usdBudgets = useContext(DollarBudgets)

  const [tokenInput, setTokenInput] = useState<string | null>(null)
  const [usdInput, setUsdInput] = useState<string | null>(null)

  if (!task) {
    return (
      <div className="flex h-full flex-col items-center justify-center gap-2 p-6 text-center text-[12.5px] text-[var(--text-muted)]">
        <Activity size={20} />
        <p>请先选择一个会话查看监控与配置</p>
      </div>
    )
  }

  const isMaster = isMasterTask(task)
  const { cpu_percent: cpu, ram_bytes: ram, ram_limit: ramLimit, quota_bytes: quota, quota_limit: quotaLimit } = telemetry
  const ramPct = ram != null && ramLimit ? (100 * ram) / ramLimit : 0
  const quotaPct = quota != null && quotaLimit ? (100 * quota) / quotaLimit : 0
  const usedTokens = (task.used_tokens ?? 0) + (task.estimated_tokens ?? 0)
  const spentUsd = liveSpent ?? task.spent_usd ?? 0
  const tokenLimit = task.token_limit ?? 0
  const usdLimit = task.budget_usd ?? 0
  const isRunning = liveState === 'RUNNING' || liveState === 'INTERRUPTING'

  return (
    <aside className="flex h-full min-h-0 flex-col gap-3.5 overflow-y-auto px-3.5 py-3 text-[12.5px]" aria-label="监控与配置">
      {/* 1. 实时资源监控 (1Hz) */}
      <section className="flex flex-col gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/45 p-3">
        <div className="flex items-center justify-between">
          <h3 className="flex items-center gap-1.5 text-[11.5px] font-semibold text-[var(--text-secondary)]">
            <Activity size={13} />
            <span>资源监控</span>
          </h3>
          <span className="numeric text-[10.5px] text-[var(--text-muted)]">1Hz</span>
        </div>

        <div className="space-y-2">
          <div>
            <div className="mb-1 flex items-center justify-between text-[11.5px]">
              <span className="inline-flex items-center gap-1.5 text-[var(--text-secondary)]">
                <Cpu size={12} /> CPU
              </span>
              <span className="numeric text-[var(--text-primary)]">{cpu == null ? '—' : `${cpu.toFixed(0)}%`}</span>
            </div>
            <ProgressBar value={cpu ?? 0} max={100} height={3} label="CPU 使用率" />
          </div>

          <div>
            <div className="mb-1 flex items-center justify-between text-[11.5px]">
              <span className="inline-flex items-center gap-1.5 text-[var(--text-secondary)]">
                <MemoryStick size={12} /> RAM
              </span>
              <span className="numeric text-[var(--text-primary)]">{valueWithLimit(ram, ramLimit)}</span>
            </div>
            <ProgressBar value={ramPct} max={100} height={3} label="RAM 使用率" />
          </div>

          <div>
            <div className="mb-1 flex items-center justify-between text-[11.5px]">
              <span className="inline-flex items-center gap-1.5 text-[var(--text-secondary)]">
                <HardDrive size={12} /> XFS 配额
              </span>
              <span className="numeric text-[var(--text-primary)]">{valueWithLimit(quota, quotaLimit)}</span>
            </div>
            <ProgressBar value={quotaPct} max={100} height={3} label="XFS 磁盘配额" />
          </div>
        </div>
      </section>

      {/* 2. 计算节点列表 */}
      <section className="flex flex-col gap-1.5">
        <div className="flex items-center justify-between px-0.5">
          <h3 className="text-[11.5px] font-semibold text-[var(--text-secondary)]">
            计算节点 <span className="numeric font-normal text-[var(--text-muted)]">({task.nodes.length})</span>
          </h3>
          <span className="text-[11px] text-[var(--text-muted)]">点击直连终端</span>
        </div>
        {task.nodes.length > 0 ? (
          <div className="flex flex-col gap-1.5">
            {task.nodes.map((node, idx) => (
              <NodeItem
                key={node.name}
                item={node}
                ip={task.network === 'lab-mesh' ? meshIPs[idx] : undefined}
                feed={feed}
                onOpenTerminal={onOpenTerminal}
              />
            ))}
          </div>
        ) : (
          <div className="rounded-[8px] border border-dashed border-[var(--border-subtle)] px-3 py-3 text-center text-[12px] text-[var(--text-muted)]">
            暂无计算节点
          </div>
        )}
      </section>

      {/* 3. 预算与用量（Master 免限额，Worker 单行快捷档位） */}
      <section className="flex flex-col gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/45 p-3">
        <h3 className="text-[11.5px] font-semibold text-[var(--text-secondary)]">
          {isMaster ? '总控用量参考' : '预算与限额'}
        </h3>

        {isMaster ? (
          <div className="space-y-2">
            <div className="flex items-center gap-2 rounded-[6px] border border-[color-mix(in_srgb,var(--status-ok)_32%,var(--border-subtle))] bg-[color-mix(in_srgb,var(--status-ok)_8%,transparent)] px-2.5 py-1.5 text-[12px] text-[var(--text-primary)]">
              <ShieldCheck size={14} className="shrink-0 text-[var(--status-ok)]" />
              <span>总控主会话免预算限制</span>
            </div>
            <div className="flex items-center justify-between text-[12px] text-[var(--text-secondary)]">
              <span>累计消耗 Token</span>
              <span className="numeric font-medium text-[var(--text-primary)]">{formatTokens(usedTokens)}</span>
            </div>
            {spentUsd > 0 && (
              <div className="flex items-center justify-between text-[12px] text-[var(--text-secondary)]">
                <span>累计费用参考</span>
                <span className="numeric font-medium text-[var(--text-primary)]">{money(spentUsd)}</span>
              </div>
            )}
          </div>
        ) : (
          <div className="space-y-2">
            <div className="flex items-center justify-between text-[12px]">
              <span className="text-[var(--text-secondary)]">已消耗 Token</span>
              <span className="numeric font-medium text-[var(--text-primary)]">
                {formatTokens(usedTokens)} / {tokenLimit > 0 ? formatTokens(tokenLimit) : '无限制'}
              </span>
            </div>
            {tokenLimit > 0 && (
              <ProgressBar value={usedTokens} max={tokenLimit} height={3} label="Token 预算使用率" />
            )}

            {/* 快捷档位 */}
            <div className="grid grid-cols-4 gap-1">
              {BUDGET_PRESETS.map((preset) => {
                const active = tokenLimit === preset.value
                return (
                  <button
                    key={preset.label}
                    type="button"
                    disabled={pending}
                    onClick={() => {
                      setTokenInput(null)
                      onConfig({ token_limit: preset.value })
                    }}
                    className={`h-7 rounded-[6px] border text-[11.5px] font-medium transition-colors ${
                      active
                        ? 'border-[var(--accent-indigo)] bg-[var(--accent-indigo-soft)] text-[var(--badge-indigo-text)]'
                        : 'border-[var(--border-default)] bg-[var(--bg-canvas)] text-[var(--text-secondary)] hover:border-[var(--border-strong)] hover:text-[var(--text-primary)]'
                    }`}
                  >
                    {preset.value === 0 ? (
                      <span className="inline-flex items-center justify-center gap-0.5">
                        <InfinityIcon size={11} />
                        <span>无限</span>
                      </span>
                    ) : (
                      preset.label
                    )}
                  </button>
                )
              })}
            </div>

            {/* 自定义单行 Token 限额 */}
            <form
              className="flex items-center gap-1.5"
              onSubmit={(e) => {
                e.preventDefault()
                const val = Number(tokenInput ?? tokenLimit)
                if (Number.isFinite(val) && val >= 0) {
                  onConfig({ token_limit: Math.min(maxTokenLimit, Math.round(val)) })
                  setTokenInput(null)
                }
              }}
            >
              <input
                type="number"
                min="0"
                max={maxTokenLimit}
                step="1000"
                disabled={pending}
                aria-label="自定义 Token 上限"
                placeholder="0 表示无限制"
                className="sbox-input numeric !h-7 !text-[12px]"
                value={tokenInput ?? String(tokenLimit)}
                onChange={(e) => setTokenInput(e.target.value)}
              />
              <button type="submit" className="sbox-btn !h-7 !px-2.5 !text-[11.5px]" disabled={pending}>
                应用
              </button>
            </form>

            {/* 可选美元上限 */}
            {usdBudgets && (
              <form
                className="flex items-center gap-1.5 pt-0.5"
                onSubmit={(e) => {
                  e.preventDefault()
                  const val = Number(usdInput ?? usdLimit)
                  if (Number.isFinite(val) && val >= 0) {
                    onConfig({ budget_usd: Math.min(maxUsdLimit, Math.round(val * 100) / 100) })
                    setUsdInput(null)
                  }
                }}
              >
                <div className="relative flex-1">
                  <span className="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-[11.5px] text-[var(--text-muted)]">
                    $
                  </span>
                  <input
                    type="number"
                    min="0"
                    max={maxUsdLimit}
                    step="0.01"
                    disabled={pending}
                    aria-label="可选美元预算上限"
                    placeholder="美元上限（0 为不限）"
                    className="sbox-input numeric !h-7 !pl-6 !text-[12px]"
                    value={usdInput ?? (usdLimit > 0 ? usdLimit.toFixed(2) : '')}
                    onChange={(e) => setUsdInput(e.target.value)}
                  />
                </div>
                <button type="submit" className="sbox-btn !h-7 !px-2.5 !text-[11.5px]" disabled={pending}>
                  应用
                </button>
              </form>
            )}
          </div>
        )}
      </section>

      {/* 4. 会话元信息与快捷操作 */}
      <section className="flex flex-col gap-2 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/45 p-3">
        <h3 className="text-[11.5px] font-semibold text-[var(--text-secondary)]">会话控制与快照</h3>
        <div className="grid grid-cols-2 gap-x-3 gap-y-1 text-[11.5px]">
          <div className="flex items-center justify-between gap-1">
            <span className="text-[var(--text-muted)]">状态</span>
            <span className="font-medium text-[var(--text-primary)]">{taskStateLabel(liveState)}</span>
          </div>
          <div className="flex items-center justify-between gap-1">
            <span className="text-[var(--text-muted)]">引擎</span>
            <span className="font-medium text-[var(--text-primary)]">{engineLabel(task.engine)}</span>
          </div>
          <div className="col-span-2 flex items-center justify-between gap-1 border-t border-[var(--border-subtle)] pt-1">
            <span className="text-[var(--text-muted)]">网络策略</span>
            <span className="font-medium text-[var(--text-primary)]">{networkLabel(task.network)}</span>
          </div>
        </div>

        <div className="mt-1 grid grid-cols-2 gap-1.5">
          <Tooltip content={checkpointReason || '创建当前工作区与会话快照'} className="w-full">
            <button
              type="button"
              className="sbox-btn !h-7.5 w-full !text-[12px]"
              disabled={!!checkpointReason || pending}
              onClick={onOpenSnapshot}
            >
              <Camera size={13} />
              <span>创建快照</span>
            </button>
          </Tooltip>
          <Tooltip content={checkpointReason || '从历史快照恢复'} className="w-full">
            <button
              type="button"
              className="sbox-btn !h-7.5 w-full !text-[12px]"
              disabled={!!checkpointReason || pending}
              onClick={onOpenRestore}
            >
              <RotateCcw size={13} />
              <span>恢复快照</span>
            </button>
          </Tooltip>
        </div>

        <Tooltip
          content={isRunning ? '任务运行中，请先停止后再释放算力资源' : '释放容器/虚拟机算力，保留工作区文件'}
          className="w-full"
        >
          <button
            type="button"
            className="sbox-btn !h-7.5 w-full !text-[12px]"
            disabled={isRunning || pending}
            onClick={onRelease}
          >
            <PowerOff size={13} />
            <span>释放算力资源</span>
          </button>
        </Tooltip>
      </section>
    </aside>
  )
}
