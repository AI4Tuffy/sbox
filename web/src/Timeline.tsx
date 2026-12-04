import { Copy, Link2, RotateCcw } from 'lucide-react'
import { memo, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { KeyboardEvent, RefObject } from 'react'
import { useStore } from 'zustand'
import { clock, errorMessage, json, taskPath } from './api'
import type { Snapshot } from './api'
import { workbenchUrl } from './navigation'
import type { WorkbenchLocation } from './navigation'
import type { Branch, Feed } from './stream'

const rowHeight = 40
const overscan = 6

type Track = { start: number; end: number }
type TimelineRow = { id: string; parent?: string; key: string; label: string; at?: string; depth: number; parentLane?: number; snapshot?: Snapshot }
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
    setRange((current) => current.first === first && current.end === end ? current : { first, end })
  }, [])
  useLayoutEffect(() => {
    const element = scroller.current
    if (!element) return
    measure()
    const observer = new ResizeObserver(measure)
    observer.observe(element)
    return () => observer.disconnect()
  }, [measure])
  const reveal = useCallback((index: number, center = false) => {
    const element = scroller.current
    if (!element) return
    const top = index * rowHeight
    if (center) element.scrollTop = Math.max(0, top - (element.clientHeight - rowHeight) / 2)
    else if (top < element.scrollTop) element.scrollTop = top
    else if (top + rowHeight > element.scrollTop + element.clientHeight) element.scrollTop = top + rowHeight - element.clientHeight
    measure()
  }, [measure])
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
    const moves: Record<string, number> = { ArrowUp: current - 1, ArrowDown: item ? current + 1 : first, PageUp: current - page, PageDown: current + page, Home: 0, End: count - 1 }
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
    branches.set(event.id, { ...event, parent: event.parent ?? previous?.parent, snapshot: event.snapshot ?? previous?.snapshot })
  }
  const snapshotsById = new Map(snapshots.map((snapshot) => [snapshot.id, snapshot]))
  const snapshotsByLeaf = new Map(snapshots.filter((snapshot) => snapshot.session_node_id).map((snapshot) => [snapshot.session_node_id, snapshot]))
  const linked = new Set<string>()
  const rows: TimelineRow[] = []
  for (const branch of branches.values()) {
    const possible = (branch.snapshot ? snapshotsById.get(branch.snapshot) : undefined) ?? snapshotsByLeaf.get(branch.id)
    const snapshot = possible && !linked.has(possible.id) ? possible : undefined
    if (snapshot) linked.add(snapshot.id)
    rows.push({ key: snapshot ? `snapshot:${snapshot.id}` : `branch:${branch.id}`, label: branch.label, at: branch.at, id: branch.id, parent: branch.parent, depth: 0, snapshot })
  }
  for (const snapshot of snapshots) {
    if (!linked.has(snapshot.id)) rows.push({ key: `snapshot:${snapshot.id}`, label: snapshot.tag, at: snapshot.at ?? snapshot.created_at, id: snapshot.id, parent: snapshot.parent_id, depth: 0, snapshot })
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
  parents.forEach((parent, index) => { if (parent !== undefined) lastChild.set(parent, index) })
  const tracks: Track[][] = []
  const free: number[] = []
  rows.forEach((row, i) => {
    const parent = parents[i]
    row.parentLane = parent === undefined ? undefined : rows[parent]!.depth
    const lane = parent !== undefined && lastChild.get(parent) === i ? rows[parent]!.depth : free.pop() ?? tracks.length
    row.depth = lane
    const track = tracks[lane] ?? (tracks[lane] = [])
    const end = lastChild.get(i)
    if (end === undefined) free.push(lane)
    else track.push({ start: i, end })
  })
  return { rows, tracks }
}

// A parent link can cross thousands of virtualized rows.
function trackPath(tracks: readonly Track[][], index: number) {
  const segments: string[] = []
  tracks.forEach((track, lane) => {
    let first = 0, end = track.length
    while (first < end) {
      const middle = Math.floor((first + end) / 2)
      if (track[middle]!.end <= index) first = middle + 1
      else end = middle
    }
    const span = track[first]
    if (span && span.start <= index) segments.push(`M${lane * 9 + 5},${span.start === index ? 20 : 0}v${span.start === index ? 20 : 40}`)
  })
  return segments.join(' ')
}

export function Timeline({ taskId, visible, snapshots, loaded, feed, error, pending, linkedSnapshot, head, restore, navigate }: {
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
  const request = useRef<AbortController | null>(null)
  const load = useCallback(async (cursor: string) => {
    if (request.current) return
    const abort = new AbortController()
    request.current = abort
    setLoading(true)
    setFailed(undefined)
    try {
      const resource = cursor ? `session-tree?${cursor}` : 'session-tree'
      const page = await json<NativePage>(taskPath(taskId, resource), { signal: abort.signal })
      if (abort.signal.aborted) return
      if (page.next && page.next === cursor) throw new Error('Session history cursor did not advance.')
      if (page.entries.length) setNative((current) => {
        const merged = new Map(current)
        for (const entry of page.entries) merged.set(entry.id, entry)
        return merged
      })
      setNext(page.next)
      setLastCursor(cursor)
    } catch (problem) {
      if (!abort.signal.aborted) setFailed({ cursor, message: errorMessage(problem) })
    } finally {
      if (!abort.signal.aborted) { request.current = null; setLoading(false) }
    }
  }, [taskId])
  useEffect(() => {
    void load('')
    return () => { request.current?.abort(); request.current = null }
  }, [load])
  useEffect(() => {
    if (!visible || loading || failed || next || refreshedVersion.current === version) return
    refreshedVersion.current = version
    void load(lastCursor)
  }, [visible, loading, failed, next, version, lastCursor, load])
  const { rows, tracks } = useMemo(() => arrangeTimeline(native, events, snapshots), [native, events, snapshots])
  const { scroller, indices, measure, reveal, handleKey, setFocused } = useHistoryWindow(rows.length)
  const selected = useMemo(() => linkedSnapshot ? rows.findIndex(({ snapshot }) => snapshot?.id === linkedSnapshot) : -1, [linkedSnapshot, rows])
  useLayoutEffect(() => {
    if (visible && selected >= 0) reveal(selected, true)
  }, [reveal, selected, visible])
  return <div className="timeline-view">
    <div className="timeline-scroll" aria-label="Snapshot timeline" role="region" tabIndex={0} ref={scroller} onScroll={measure} onKeyDown={handleKey} {...rowFocus(scroller, setFocused)}>
      <div className="timeline-list" role="list" aria-label="Session history and snapshots" aria-busy={loading} style={{ height: rows.length * rowHeight, minWidth: tracks.length * 9 + 220 }}>
        {indices.map((index) => {
          const row = rows[index]!
          return <TimelineItem key={row.key} row={row} tracks={tracks} head={!!head && row.snapshot?.id === head} index={index} size={next ? -1 : rows.length} taskId={taskId} selected={index === selected} pending={pending} navigate={navigate} restore={restore} />
        })}
      </div>
      {!rows.length && !loading && !failed && !error && <div className="empty-state"><Copy size={25} /><h2>No history or snapshots</h2></div>}
    </div>
    <div className="timeline-footer">
      <span className={failed || error ? 'form-error' : 'muted'} role={failed || error ? 'alert' : 'status'}>
        {failed?.message || error || (loading ? 'Loading history…' : linkedSnapshot && loaded && selected < 0 ? 'Snapshot unavailable' : '')}
      </span>
      <button className="button" type="button" aria-disabled={loading} onClick={() => void load(failed?.cursor ?? next ?? lastCursor)}>
        {failed ? 'Retry history' : next || loading ? 'Load more entries' : 'Refresh entries'}
      </button>
    </div>
  </div>
}

const TimelineItem = memo(function TimelineItem({ row, tracks, head, index, size, taskId, selected, pending, navigate, restore }: {
  row: TimelineRow; tracks: Track[][]; head: boolean; index: number; size: number; taskId: string; selected: boolean; pending: boolean
  navigate: (location: WorkbenchLocation) => void; restore: (snapshot: Snapshot) => void
}) {
  const snapshot = row.snapshot
  const target = snapshot ? { task: taskId, view: 'Timeline' as const, snapshot: snapshot.id } : undefined
  const details = <><svg aria-hidden="true" width={tracks.length * 9 + 3} height="40" className="history-lanes">
    <path d={trackPath(tracks, index)} stroke="currentColor" fill="none" />
    {row.parentLane !== undefined && <path d={`M ${row.parentLane*9+5} 0 L ${row.depth*9+5} 20`} stroke="currentColor" fill="none" />}
    <circle cx={row.depth*9+5} cy="20" r="3" fill="currentColor" />
  </svg><span className="timeline-name" title={row.label}>{row.label}</span>{head && <small>HEAD</small>}<time className="numeric" dateTime={row.at}>{clock(row.at)}</time></>
  return <div className="history-item" role="listitem" aria-posinset={index + 1} aria-setsize={size} tabIndex={-1} data-history-index={index}
    style={{ top: index * rowHeight }}>
    {snapshot && target ? <>
      <button type="button" className="timeline-row" aria-label={`Select ${snapshot.tag}`} onClick={() => navigate(target)}>{details}</button>
      <button className="button" type="button" aria-label={`Restore ${snapshot.tag}`} onClick={() => restore(snapshot)} disabled={pending}><RotateCcw size={13} /> Restore</button>
      <a className="icon-button timeline-link" href={workbenchUrl(target)} title={`Link to ${snapshot.tag}`} aria-label={`Link to ${snapshot.tag}`} aria-current={selected ? 'location' : undefined} onClick={(event) => {
        if (event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
        event.preventDefault()
        navigate(target)
      }}><Link2 size={14} /></a>
    </> : <div className="timeline-row" title="No checkpoint was captured for this entry">{details}</div>}
  </div>
})

export function SnapshotPicker({ snapshots, loaded, error, pending, restore }: {
  snapshots: readonly Snapshot[]; loaded: boolean; error: string; pending: boolean; restore: (snapshot: Snapshot) => void
}) {
  const [selected, select] = useState<string>()
  const choice = snapshots.find((item) => item.id === selected)
  const { scroller, indices, measure, handleKey, setFocused } = useHistoryWindow(snapshots.length)
  return <div className="dialog-form snapshot-picker">
    <div className="snapshot-list" ref={scroller} tabIndex={snapshots.length ? 0 : -1} role="region" aria-label="Available snapshots" onScroll={measure} onKeyDown={handleKey} {...rowFocus(scroller, setFocused)}>
      {snapshots.length ? <div role="list" className="timeline-list" style={{ height: snapshots.length * rowHeight }}>
        {indices.map((index) => {
          const snapshot = snapshots[index]!
          return <div className="history-item" key={snapshot.id} role="listitem" aria-posinset={index + 1} aria-setsize={snapshots.length} data-history-index={index} tabIndex={-1} style={{ top: index * rowHeight }}>
            <button className="button snapshot-option" aria-pressed={snapshot.id === selected} type="button" onClick={() => select(snapshot.id)} disabled={pending}><RotateCcw size={14} /><span>{snapshot.tag}</span><time className="numeric" dateTime={snapshot.at ?? snapshot.created_at}>{clock(snapshot.at ?? snapshot.created_at)}</time></button>
          </div>
        })}
      </div> : <p className={error ? 'form-error' : 'muted'} role={error ? 'alert' : 'status'}>{error || (loaded ? 'No snapshots' : 'Loading snapshots…')}</p>}
    </div>
    {choice && <p>{choice.tag} · {choice.at ?? choice.created_at}</p>}
    <button className="button" type="button" disabled={!choice || pending} onClick={() => choice && restore(choice)}>Restore selected snapshot</button>
  </div>
}
