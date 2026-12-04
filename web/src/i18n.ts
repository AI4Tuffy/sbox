/**
 * 全站自然中文文案与状态映射（保留专业代号：Pi、Claude、L1、L2、L3、GDB、WebGL、Canvas、DOM、XFS、HEAD、RPC、API）。
 */

export const TASK_STATE_LABELS: Readonly<Record<string, string>> = {
  RUNNING: '运行中',
  QUEUED: '排队中',
  INTERRUPTING: '正在停止',
  PAUSED: '已暂停',
  IDLE: '空闲',
  FAILED: '执行失败',
}

export function taskStateLabel(state?: string | null): string {
  if (!state) return '未知'
  return TASK_STATE_LABELS[state.toUpperCase()] ?? state
}

export const NODE_STATE_LABELS: Readonly<Record<string, string>> = {
  READY: '就绪',
  RUNNING: '运行中',
  ACTIVE: '活跃',
  ONLINE: '在线',
  IDLE: '空闲',
  STARTING: '启动中',
  STOPPING: '停止中',
  STOPPED: '已停止',
  OFFLINE: '离线',
  FAILED: '异常',
  CRASHED: '已崩溃',
  UNAVAILABLE: '不可用',
}

export function nodeStateLabel(state?: string | null): string {
  if (!state) return '未知'
  return NODE_STATE_LABELS[state.toUpperCase()] ?? state
}

export const NETWORK_LABELS: Readonly<Record<string, string>> = {
  offline: '离线隔离',
  'lab-mesh': '实验室内网',
  'pull-only': '仅拉取依赖',
  audited: '审计联网',
}

export const NETWORK_DESCRIPTIONS: Readonly<Record<string, string>> = {
  offline: '完全断网，禁止一切出站与内网通信，适用于敏感样本分析',
  'lab-mesh': '允许接入实验室内网（Mesh）节点互通，禁止访问公网',
  'pull-only': '仅允许拉取软件包与依赖镜像，阻断其他外部连接',
  audited: '允许经代理审计的联网访问，所有出站请求均留痕',
}

export function networkLabel(net?: string | null): string {
  if (!net) return '未知网络'
  return NETWORK_LABELS[net] ?? net
}

export function networkDesc(net?: string | null): string {
  if (!net) return ''
  return NETWORK_DESCRIPTIONS[net] ?? ''
}

export const THINKING_LABELS: Readonly<Record<string, string>> = {
  off: '关闭',
  minimal: '极低',
  low: '低',
  medium: '中',
  high: '高',
  xhigh: '极高',
}

export function thinkingLabel(level?: string | null): string {
  if (!level) return '默认'
  return THINKING_LABELS[level.toLowerCase()] ?? level
}

export const ENGINE_LABELS: Readonly<Record<string, string>> = {
  pi: 'Pi',
  claude: 'Claude',
}

export function engineLabel(engine?: string | null): string {
  if (!engine) return '未知引擎'
  return ENGINE_LABELS[engine.toLowerCase()] ?? engine
}

export const CONNECTION_LABELS: Readonly<Record<string, string>> = {
  live: '实时已连接',
  connecting: '连接中…',
  reconnecting: '断线重连中…',
  unauthorized: '需重新登录',
}

export function connectionLabel(conn?: string | null): string {
  if (!conn) return '未连接'
  return CONNECTION_LABELS[conn] ?? conn
}

export const DELIVERABLE_KIND_LABELS: Readonly<Record<string, string>> = {
  report: '分析报告',
  script: '利用/验证脚本',
  log: '取证日志',
  binary: '二进制产物',
}

export function deliverableKindLabel(kind?: string | null): string {
  if (!kind) return '其他产物'
  return DELIVERABLE_KIND_LABELS[kind.toLowerCase()] ?? kind
}

export const REPORT_STATUS_LABELS: Readonly<Record<string, string>> = {
  success: '成功',
  partial: '部分完成',
  blocked: '受阻',
  failed: '失败',
}

export function reportStatusLabel(status?: string | null): string {
  if (!status) return '未知'
  return REPORT_STATUS_LABELS[status.toLowerCase()] ?? status
}

export const BOARD_STEP_STATUS_LABELS: Readonly<Record<string, string>> = {
  pending: '待执行',
  active: '进行中',
  in_progress: '进行中',
  done: '已完成',
  blocked: '受阻',
}

export function boardStepStatusLabel(status?: string | null): string {
  if (!status) return '待执行'
  return BOARD_STEP_STATUS_LABELS[status.toLowerCase()] ?? status
}

export const PANEL_LABELS = {
  files: '文件与产物',
  terminal: '节点终端',
  timeline: '快照时间线',
  inspector: '任务检视',
} as const

export const STREAM_LABELS = {
  user: '我',
  userSteer: '插话引导',
  userFollowUp: '排队追问',
  assistant: '智能体',
  thinking: '思考过程',
  budgetExceeded: '预算已达上限',
  interrupted: '已停止生成',
  runtimeError: '运行时错误',
  checkpointUnavailable: '快照检查点暂不可用',
  compacted: '上下文已压缩',
  compactionFailed: '上下文压缩失败',
} as const

export const UI_TEXT = {
  confirm: '确认',
  cancel: '取消',
  close: '关闭',
  search: '搜索…',
  emptySearch: '没有匹配项',
  download: '下载',
  loading: '加载中…',
  loadOlder: '加载更早消息',
  noMoreHistory: '已到最早消息',
} as const
