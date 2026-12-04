import { Copy, GitCommitHorizontal, Link2, RefreshCw, RotateCcw, Trash2 } from 'lucide-react'
import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { KeyboardEvent, RefObject } from 'react'
import { useStore } from 'zustand'
import { clock, errorMessage, json, taskPath } from './api'
import type { Snapshot } from './api'
import { Badge, Tooltip, pushToast } from './components/ui'
import { workbenchUrl } from './navigation'
import type { WorkbenchLocation } from './navigation'
import type { Branch, Feed } from './stream'

const rowHeight = 40
const overscan = 6

type Track = { start: number; end: number }
type TimelineRow = {
  id: string
  parent?: string
  key: string
  label: string
  at?: string
  depth: number
  parentLane?: number
  snapshot?: Snapshot
}
type NativePage = { entries: Branch[]; next?: string }

function useHistoryWindow(count: number) {
  const scroller = useRef<HTMLDivElement>(null)
  const [range, setRange] = useState({ first: 0, end: 24 })
  const [focused, setFocused] = useState(-1)
  const [toFocus, setToFocus] = useState(-1)
  const measure = useCallback(() => {
    const element = scroller.current
    if (!element) return
    const first = Math.max(0, Math.floor(element.scrollTop / rowHeight) - overscan)
    const end = Math.ceil((element.scrollTop + element.clientHeight) / rowHeight) + overscan
    setRange((current) => (current.first === first && current.end === end ? current : { first, end }))
  }, [])
  useLayoutEffect(() => {
    const element = scroller.current
    if (!element) return
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(element)
    return () => observer.disconnect()
  }, [measure])
  const reveal = useCallback(
    (index: number, center = false) => {
      const element = scroller.current
      if (!element) return
      const top = index * rowHeight
      if (center) element.scrollTop = Math.max(0, top - (element.clientHeight - rowHeight) / 2)
      else if (top < element.scrollTop) element.scrollTop = top
      else if (top + rowHeight > element.scrollTop + element.clientHeight) {
        element.scrollTop = top + rowHeight - element.clientHeight
      }
      measure()
    },
    [measure],
  )
  const start = Math.min(range.first, count)
  const indices = Array.from({ length: Math.max(0, Math.min(range.end, count) - start) }, (_, index) => start + index)
  if (focused >= 0 && focused < count && !indices.includes(focused)) {
    if (focused < start) indices.unshift(focused)
    else indices.push(focused)
  }
  useLayoutEffect(() => {
    if (toFocus < 0) return
    const item = scroller.current?.querySelector<HTMLElement>(`[data-history-index="${toFocus}"]`)
    if (!item) return
    const target = item.querySelector<HTMLElement>('button:not(:disabled)') ?? item
    target.focus({ preventScroll: true })
    setToFocus(-1)
  }, [range, toFocus])
  const handleKey = (event: KeyboardEvent<HTMLDivElement>) => {
    if (!count || event.altKey || event.ctrlKey || event.metaKey) return
    const element = event.currentTarget
    const target = event.target as HTMLElement
    const item = target.closest<HTMLElement>('[data-history-index]')
    const first = Math.floor(element.scrollTop / rowHeight)
    const current = item ? Number(item.dataset.historyIndex) : first
    const page = Math.max(1, Math.floor(element.clientHeight / rowHeight) - 1)
    const moves: Record<string, number> = {
      ArrowUp: current - 1,
      ArrowDown: item ? current + 1 : first,
      PageUp: current - page,
      PageDown: current + page,
      Home: 0,
      End: count - 1,
    }
    const next = moves[event.key]
    if (next === undefined) return
    event.preventDefault()
    const index = Math.max(0, Math.min(next, count - 1))
    reveal(index)
    setToFocus(index)
  }
  return { scroller, indices, measure, reveal, handleKey, setFocused }
}

function rowFocus(scroller: RefObject<HTMLDivElement | null>, setFocused: (index: number) => void) {
  return {
    onFocus: (event: React.FocusEvent<HTMLElement>) => {
      const row = event.target.closest<HTMLElement>('[data-history-index]')
      setFocused(row ? Number(row.dataset.historyIndex) : -1)
    },
    onBlur: (event: React.FocusEvent<HTMLElement>) => {
      if (!scroller.current?.contains(event.relatedTarget)) setFocused(-1)
    },
  }
}

function arrangeTimeline(native: ReadonlyMap<string, Branch>, events: readonly Branch[], snapshots: readonly Snapshot[]) {
  const branches = new Map(native)
  for (const event of events) {
    const previous = branches.get(event.id)
    branches.set(event.id, {
      ...event,
      parent: event.parent ?? previous?.parent,
      snapshot: event.snapshot ?? previous?.snapshot,
    })
  }
  const snapshotsById = new Map(snapshots.map((snapshot) => [snapshot.id, snapshot]))
  const snapshotsByLeaf = new Map(
    snapshots.filter((snapshot) => snapshot.session_node_id).map((snapshot) => [snapshot.session_node_id, snapshot]),
  )
  const linked = new Set<string>()
  const rows: TimelineRow[] = []
  for (const branch of branches.values()) {
    const possible =
      (branch.snapshot ? snapshotsById.get(branch.snapshot) : undefined) ?? snapshotsByLeaf.get(branch.id)
    const snapshot = possible && !linked.has(possible.id) ? possible : undefined
    if (snapshot) linked.add(snapshot.id)
    rows.push({
      key: snapshot ? `snapshot:${snapshot.id}` : `branch:${branch.id}`,
      label: branch.label,
      at: branch.at,
      id: branch.id,
      parent: branch.parent,
      depth: 0,
      snapshot,
    })
  }
  for (const snapshot of snapshots) {
    if (!linked.has(snapshot.id)) {
      rows.push({
        key: `snapshot:${snapshot.id}`,
        label: snapshot.tag,
        at: snapshot.at ?? snapshot.created_at,
        id: snapshot.id,
        parent: snapshot.parent_id,
        depth: 0,
        snapshot,
      })
    }
  }
  rows.sort((left, right) => {
    const a = left.at ?? ''
    const b = right.at ?? ''
    return a < b ? -1 : a > b ? 1 : 0
  })
  const indices = new Map<string, number>()
  rows.forEach((row, index) => {
    indices.set(row.id, index)
    if (row.snapshot) indices.set(row.snapshot.id, index)
  })
  const parents = rows.map(({ parent }, i) => {
    const index = parent ? indices.get(parent) : undefined
    return index !== undefined && index < i ? index : undefined
  })
  const lastChild = new Map<number, number>()
  parents.forEach((parent, index) => {
    if (parent !== undefined) lastChild.set(parent, index)
  })
  const tracks: Track[][] = []
  const free: number[] = []
  rows.forEach((row, i) => {
    const parent = parents[i]
    row.parentLane = parent === undefined ? undefined : rows[parent]!.depth
    const lane = parent !== undefined && lastChild.get(parent) === i ? rows[parent]!.depth : (free.pop() ?? tracks.length)
    row.depth = lane
    const track = tracks[lane] ?? (tracks[lane] = [])
    const end = lastChild.get(i)
    if (end === undefined) free.push(lane)
    else track.push({ start: i, end })
  })
  return { rows, tracks }
}

function trackPath(tracks: readonly Track[][], index: number) {
  const segments: string[] = []
  tracks.forEach((track, lane) => {
    let first = 0
    let end = track.length
    while (first < end) {
      const middle = Math.floor((first + end) / 2)
      if (track[middle]!.end <= index) first = middle + 1
      else end = middle
    }
    const span = track[first]
    if (span && span.start <= index) {
      segments.push(`M${lane * 9 + 5},${span.start === index ? 20 : 0}v${span.start === index ? 20 : 40}`)
    }
  })
  return segments.join(' ')
}

export function Timeline({
  taskId,
  visible,
  snapshots,
  loaded,
  feed,
  error,
  pending,
  linkedSnapshot,
  head,
  restore,
  onDelete,
  navigate,
}: {
  taskId: string
  visible: boolean
  snapshots: readonly Snapshot[]
  loaded: boolean
  feed: Feed
  error: string
  pending: boolean
  head?: string
  linkedSnapshot?: string
  restore: (snapshot: Snapshot) => void
  onDelete?: (snapshot: Snapshot) => void
  navigate: (location: WorkbenchLocation) => void
}) {
  const events = useStore(feed, (state) => state.branches)
  const version = useStore(feed, (state) => state.snapshotsVersion)
  const refreshedVersion = useRef(version)
  const [native, setNative] = useState<ReadonlyMap<string, Branch>>(() => new Map())
  const [next, setNext] = useState<string>()
  const [lastCursor, setLastCursor] = useState('')
  const [loading, setLoading] = useState(true)
  const [failed, setFailed] = useState<{ cursor: string; message: string }>()
  const [activeSnapshotId, setActiveSnapshotId] = useState<string | undefined>(linkedSnapshot)
  const requestRef = useRef<AbortController | null>(null)

  useEffect(() => {
    if (linkedSnapshot) setActiveSnapshotId(linkedSnapshot)
  }, [linkedSnapshot])

  const load = useCallback(
    async (cursor: string) => {
      if (requestRef.current) return
      const abort = new AbortController()
      requestRef.current = abort
      setLoading(true)
      setFailed(undefined)
      try {
        const resource = cursor ? `session-tree?${cursor}` : 'session-tree'
        const page = await json<NativePage>(taskPath(taskId, resource), { signal: abort.signal })
        if (abort.signal.aborted) return
        if (page.next && page.next === cursor) throw new Error('会话历史游标未推进')
        if (page.entries.length) {
          setNative((current) => {
            const merged = new Map(current)
            for (const entry of page.entries) merged.set(entry.id, entry)
            return merged
          })
        }
        setNext(page.next)
        setLastCursor(cursor)
      } catch (problem) {
        if (!abort.signal.aborted) setFailed({ cursor, message: errorMessage(problem) })
      } finally {
        if (!abort.signal.aborted) {
          requestRef.current = null
          setLoading(false)
        }
      }
    },
    [taskId],
  )

  useEffect(() => {
    void load('')
    return () => {
      requestRef.current?.abort()
      requestRef.current = null
    }
  }, [load])

  useEffect(() => {
    if (!visible || loading || failed || next || refreshedVersion.current === version) return
    refreshedVersion.current = version
    void load(lastCursor)
  }, [visible, loading, failed, next, version, lastCursor, load])

  const { rows, tracks } = useMemo(() => arrangeTimeline(native, events, snapshots), [native, events, snapshots])
  const { scroller, indices, measure, reveal, handleKey, setFocused } = useHistoryWindow(rows.length)
  const selectedIdx = useMemo(
    () => (activeSnapshotId ? rows.findIndex(({ snapshot }) => snapshot?.id === activeSnapshotId) : -1),
    [activeSnapshotId, rows],
  )
  const selectedSnapshot = useMemo(
    () => (activeSnapshotId ? snapshots.find((s) => s.id === activeSnapshotId) : undefined),
    [activeSnapshotId, snapshots],
  )

  useLayoutEffect(() => {
    if (visible && selectedIdx >= 0) reveal(selectedIdx, true)
  }, [reveal, selectedIdx, visible])

  const copySnapshotLink = (snapshot: Snapshot) => {
    const rel = workbenchUrl({ task: taskId, panel: 'timeline', snapshot: snapshot.id })
    const full = new URL(rel, location.origin).href
    void navigator.clipboard.writeText(full).then(
      () => pushToast(`已复制快照「${snapshot.tag}」链接`, { tone: 'ok', durationMs: 2200 }),
      () => pushToast('复制链接失败', { tone: 'danger' }),
    )
  }

  return (
    <div className="flex h-full min-h-0 flex-col">
      {/* 图例说明 */}
      <div className="flex shrink-0 items-center justify-between border-b border-[var(--border-subtle)] px-3.5 py-2 text-[11.5px] text-[var(--text-secondary)]">
        <div className="flex items-center gap-3">
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2.5 w-2.5 rounded-full bg-[var(--accent-indigo)]" />
            <span>检查点 ({snapshots.length})</span>
          </span>
          <span className="inline-flex items-center gap-1.5">
            <span className="h-2 w-2 rounded-full border border-[var(--text-muted)] bg-[var(--bg-canvas)]" />
            <span>历史节点</span>
          </span>
        </div>
        <button
          type="button"
          className="sbox-icon-btn !h-6 !w-6"
          disabled={loading}
          onClick={() => void load(failed?.cursor ?? next ?? lastCursor)}
          title={failed ? '重试加载历史' : next ? '加载更多历史' : '刷新历史'}
          aria-label="刷新时间线"
        >
          <RefreshCw size={12} className={loading ? 'spin' : ''} />
        </button>
      </div>

      {/* 选中检查点详情卡片 */}
      {selectedSnapshot && (
        <div className="shrink-0 border-b border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/70 px-3.5 py-2.5">
          <div className="flex items-start justify-between gap-2">
            <div className="min-w-0">
              <div className="flex items-center gap-1.5">
                <span className="truncate text-[13px] font-semibold text-[var(--text-primary)]">
                  {selectedSnapshot.tag}
                </span>
                {head === selectedSnapshot.id && (
                  <Badge size="xs" tone="ok">
                    HEAD
                  </Badge>
                )}
              </div>
              <div className="numeric mt-0.5 text-[11px] text-[var(--text-muted)]">
                创建时间：{clock(selectedSnapshot.at ?? selectedSnapshot.created_at)}
              </div>
            </div>
            <div className="flex shrink-0 items-center gap-1.5">
              <Tooltip content="复制快照链接">
                <button
                  type="button"
                  className="sbox-icon-btn !h-7 !w-7"
                  onClick={() => copySnapshotLink(selectedSnapshot)}
                  aria-label="复制快照链接"
                >
                  <Link2 size={13} />
                </button>
              </Tooltip>
              <button
                type="button"
                className="sbox-btn sbox-btn-primary !h-7 !px-2.5 !text-[11.5px]"
                disabled={pending}
                onClick={() => restore(selectedSnapshot)}
              >
                <RotateCcw size={12} />
                <span>恢复此快照</span>
              </button>
            </div>
          </div>
        </div>
      )}

      {/* 虚拟化时间线列表 */}
      <div
        className="timeline-scroll"
        aria-label="快照时间线"
        role="region"
        tabIndex={0}
        ref={scroller}
        onScroll={measure}
        onKeyDown={handleKey}
        {...rowFocus(scroller, setFocused)}
      >
        {rows.length > 0 ? (
          <div
            className="timeline-list"
            role="list"
            aria-label="会话历史与快照检查点"
            aria-busy={loading}
            style={{ height: rows.length * rowHeight, minWidth: tracks.length * 9 + 220 }}
          >
            {indices.map((index) => {
              const row = rows[index]!
              return (
                <TimelineItem
                  key={row.key}
                  row={row}
                  tracks={tracks}
                  head={!!head && row.snapshot?.id === head}
                  index={index}
                  size={next ? -1 : rows.length}
                  taskId={taskId}
                  selected={index === selectedIdx}
                  pending={pending}
                  onSelect={(snap) => {
                    setActiveSnapshotId(snap.id)
                    navigate({ task: taskId, panel: 'timeline', view: 'Timeline', snapshot: snap.id })
                  }}
                  onCopyLink={copySnapshotLink}
                  restore={restore}
                  onDelete={onDelete}
                />
              )
            })}
          </div>
        ) : (
          !loading &&
          !failed &&
          !error && (
            <div className="flex h-full flex-col items-center justify-center gap-2 p-6 text-center text-[12.5px] text-[var(--text-muted)]">
              <GitCommitHorizontal size={22} />
              <p>暂无会话历史或快照检查点</p>
            </div>
          )
        )}
      </div>

      {/* 底部状态与加载更多 */}
      <div className="flex shrink-0 items-center justify-between gap-2 border-t border-[var(--border-subtle)] bg-[var(--bg-surface-1)] px-3 py-2 text-[11.5px]">
        <span
          className={`truncate ${failed || error ? 'text-[var(--status-danger)]' : 'text-[var(--text-secondary)]'}`}
          role={failed || error ? 'alert' : 'status'}
        >
          {failed?.message ||
            error ||
            (loading
              ? '正在加载历史记录…'
              : linkedSnapshot && loaded && selectedIdx < 0
                ? '指定的快照不存在或已清理'
                : `共 ${rows.length} 条记录`)}
        </span>
        {(failed || next) && (
          <button
            type="button"
            className="sbox-btn !h-6 !px-2 !text-[11px]"
            disabled={loading}
            onClick={() => void load(failed?.cursor ?? next ?? lastCursor)}
          >
            {failed ? '重试' : '加载更多'}
          </button>
        )}
      </div>
    </div>
  )
}

const TimelineItem = memo(function TimelineItem({
  row,
  tracks,
  head,
  index,
  size,
  selected,
  pending,
  onSelect,
  onCopyLink,
  restore,
  onDelete,
}: {
  row: TimelineRow
  tracks: Track[][]
  head: boolean
  index: number
  size: number
  taskId: string
  selected: boolean
  pending: boolean
  onSelect: (snapshot: Snapshot) => void
  onCopyLink: (snapshot: Snapshot) => void
  restore: (snapshot: Snapshot) => void
  onDelete?: (snapshot: Snapshot) => void
}) {
  const snapshot = row.snapshot
  const laneWidth = Math.max(18, tracks.length * 9 + 6)
  const graph = (
    <svg aria-hidden="true" width={laneWidth} height="40" className="shrink-0 text-[var(--border-strong)]">
      <path d={trackPath(tracks, index)} stroke="currentColor" strokeWidth="1.5" fill="none" />
      {row.parentLane !== undefined && (
        <path
          d={`M ${row.parentLane * 9 + 5} 0 L ${row.depth * 9 + 5} 20`}
          stroke="currentColor"
          strokeWidth="1.5"
          fill="none"
        />
      )}
      {snapshot ? (
        <circle cx={row.depth * 9 + 5} cy={20} r={4} fill="var(--accent-indigo)" />
      ) : (
        <circle
          cx={row.depth * 9 + 5}
          cy={20}
          r={2.8}
          fill="var(--bg-canvas)"
          stroke="var(--text-muted)"
          strokeWidth="1.5"
        />
      )}
    </svg>
  )

  return (
    <div
      className={`history-item ${selected ? 'selected' : ''}`}
      role="listitem"
      aria-posinset={index + 1}
      aria-setsize={size}
      tabIndex={-1}
      data-history-index={index}
      style={{ top: index * rowHeight }}
    >
      {snapshot ? (
        <>
          <button
            type="button"
            className="flex min-w-0 flex-1 items-center gap-1.5 text-left"
            onClick={() => onSelect(snapshot)}
          >
            {graph}
            <span className="truncate text-[12.5px] font-medium text-[var(--text-primary)]" title={row.label}>
              {row.label}
            </span>
            {head && (
              <Badge size="xs" tone="ok">
                HEAD
              </Badge>
            )}
            <Badge size="xs" tone="indigo">
              检查点
            </Badge>
            <time className="numeric ml-auto shrink-0 text-[11px] text-[var(--text-muted)]" dateTime={row.at}>
              {clock(row.at)}
            </time>
          </button>
          <Tooltip content="复制快照链接">
            <button
              type="button"
              className="sbox-icon-btn !h-6 !w-6"
              aria-label={`复制 ${snapshot.tag} 链接`}
              onClick={() => onCopyLink(snapshot)}
            >
              <Link2 size={12} />
            </button>
          </Tooltip>
          <Tooltip content="恢复此快照">
            <button
              type="button"
              className="sbox-icon-btn !h-6 !w-6"
              aria-label={`恢复 ${snapshot.tag}`}
              disabled={pending}
              onClick={() => restore(snapshot)}
            >
              <RotateCcw size={12} />
            </button>
          </Tooltip>
          {onDelete && !head && (
            <Tooltip content="删除快照">
              <button
                type="button"
                className="sbox-icon-btn !h-6 !w-6 hover:!text-[var(--status-danger)]"
                aria-label={`删除快照 ${snapshot.tag}`}
                disabled={pending}
                onClick={() => onDelete(snapshot)}
              >
                <Trash2 size={12} />
              </button>
            </Tooltip>
          )}
        </>
      ) : (
        <div className="flex min-w-0 flex-1 items-center gap-1.5 text-[var(--text-muted)]" title="该历史节点未创建检查点">
          {graph}
          <span className="truncate text-[12px]" title={row.label}>
            {row.label}
          </span>
          <time className="numeric ml-auto shrink-0 text-[11px]" dateTime={row.at}>
            {clock(row.at)}
          </time>
        </div>
      )}
    </div>
  )
})

export function SnapshotPicker({
  snapshots,
  loaded,
  error,
  pending,
  restore,
}: {
  snapshots: readonly Snapshot[]
  loaded: boolean
  error: string
  pending: boolean
  restore: (snapshot: Snapshot) => void
}) {
  const [selected, select] = useState<string>()
  const choice = snapshots.find((item) => item.id === selected)

  return (
    <div className="flex flex-col gap-3">
      {snapshots.length > 0 ? (
        <div className="max-h-72 overflow-y-auto rounded-lg border border-[var(--border-subtle)] bg-[var(--bg-canvas)] divide-y divide-[var(--border-subtle)]">
          {snapshots.map((snap) => (
            <button
              key={snap.id}
              type="button"
              disabled={pending}
              aria-pressed={snap.id === selected}
              onClick={() => select(snap.id)}
              className={`flex w-full items-center gap-2.5 px-3 py-2 text-left text-[12.5px] ${
                snap.id === selected
                  ? 'bg-[var(--accent-indigo-soft)] text-[var(--text-primary)]'
                  : 'text-[var(--text-secondary)] hover:bg-[var(--bg-surface-2)]'
              }`}
            >
              <Copy size={13} className="shrink-0 text-[var(--accent-indigo)]" />
              <span className="min-w-0 flex-1 truncate font-medium text-[var(--text-primary)]">{snap.tag}</span>
              <time className="numeric shrink-0 text-[11px] text-[var(--text-muted)]">
                {clock(snap.at ?? snap.created_at)}
              </time>
            </button>
          ))}
        </div>
      ) : (
        <p className={`py-6 text-center text-[12.5px] ${error ? 'text-[var(--status-danger)]' : 'text-[var(--text-muted)]'}`}>
          {error || (loaded ? '暂无可用快照' : '正在加载快照列表…')}
        </p>
      )}

      <div className="flex items-center justify-end gap-2">
        <button
          type="button"
          className="sbox-btn sbox-btn-primary"
          disabled={!choice || pending}
          onClick={() => choice && restore(choice)}
        >
          <RotateCcw size={13} />
          <span>恢复选中快照</span>
        </button>
      </div>
    </div>
  )
}
