export const views = ['Session', 'Terminal', 'Timeline', 'Files'] as const
export type View = (typeof views)[number]
export type WorkbenchLocation = { task?: string; view: View; snapshot?: string }

export function readLocation(): WorkbenchLocation {
  const query = new URLSearchParams(location.search)
  const task = query.get('task') || undefined
  const requestedView = query.get('view')
  const snapshot = task ? query.get('snapshot') || undefined : undefined
  const view = views.find((item) => item.toLowerCase() === requestedView) ?? (snapshot ? 'Timeline' : 'Session')
  return { task, view, snapshot: view === 'Timeline' ? snapshot : undefined }
}

export function workbenchUrl({ task, view, snapshot }: WorkbenchLocation) {
  const url = new URL(location.href)
  if (task) url.searchParams.set('task', task)
  else url.searchParams.delete('task')
  if (view === 'Session') url.searchParams.delete('view')
  else url.searchParams.set('view', view.toLowerCase())
  if (task && view === 'Timeline' && snapshot) url.searchParams.set('snapshot', snapshot)
  else url.searchParams.delete('snapshot')
  return `${url.pathname}${url.search}${url.hash}`
}
