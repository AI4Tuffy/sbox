export const drawerPanels = ['files', 'terminal', 'timeline', 'inspector'] as const
export type DrawerPanel = (typeof drawerPanels)[number]

/** 保留旧版 URL `?view=` 查询参数映射以兼容既有书签与深链 */
export const views = ['Session', 'Terminal', 'Timeline', 'Files'] as const
export type View = (typeof views)[number]

export type WorkbenchLocation = {
  task?: string
  panel?: DrawerPanel | null
  snapshot?: string
  /** 向后兼容旧版路由字段（自动与 panel 同步映射） */
  view: View
}

export type WorkbenchLocationInput = {
  task?: string
  panel?: DrawerPanel | null
  snapshot?: string
  view?: View
}

export function viewToPanel(view?: View | string | null): DrawerPanel | null {
  switch (view?.toLowerCase()) {
    case 'files':
      return 'files'
    case 'terminal':
      return 'terminal'
    case 'timeline':
      return 'timeline'
    case 'inspector':
      return 'inspector'
    default:
      return null
  }
}

export function panelToView(panel?: DrawerPanel | null): View {
  switch (panel) {
    case 'files':
      return 'Files'
    case 'terminal':
      return 'Terminal'
    case 'timeline':
      return 'Timeline'
    default:
      return 'Session'
  }
}

function parsePanel(raw: string | null): DrawerPanel | null {
  if (!raw) return null
  const lowered = raw.toLowerCase()
  return drawerPanels.find((item) => item === lowered) ?? null
}

export function readLocation(): WorkbenchLocation {
  const query = new URLSearchParams(location.search)
  const task = query.get('task') || undefined
  const snapshot = task ? query.get('snapshot') || undefined : undefined
  const requestedPanel = parsePanel(query.get('panel'))
  const requestedView = query.get('view')

  let panel: DrawerPanel | null = requestedPanel
  if (panel === null && requestedView) {
    panel = viewToPanel(requestedView)
  }
  if (panel === null && snapshot) {
    panel = 'timeline'
  }

  const view = panelToView(panel)
  return {
    task,
    panel,
    view,
    snapshot: panel === 'timeline' ? snapshot : undefined,
  }
}

export function workbenchUrl({ task, panel, view, snapshot }: WorkbenchLocationInput): string {
  const url = new URL(location.href)
  const resolvedPanel: DrawerPanel | null = panel !== undefined ? panel : view !== undefined ? viewToPanel(view) : null

  if (task) url.searchParams.set('task', task)
  else url.searchParams.delete('task')

  url.searchParams.delete('view')
  if (resolvedPanel) url.searchParams.set('panel', resolvedPanel)
  else url.searchParams.delete('panel')

  if (task && resolvedPanel === 'timeline' && snapshot) url.searchParams.set('snapshot', snapshot)
  else url.searchParams.delete('snapshot')

  return `${url.pathname}${url.search}${url.hash}`
}
