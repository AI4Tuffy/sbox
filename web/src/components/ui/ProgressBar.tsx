export type ProgressTone = 'indigo' | 'ok' | 'warn' | 'danger' | 'auto'

export type ProgressBarProps = {
  value: number
  max?: number
  height?: 2 | 3 | 4 | 5
  tone?: ProgressTone
  indeterminate?: boolean
  label?: string
  className?: string
}

const FILL_CLASSES: Record<Exclude<ProgressTone, 'auto'>, string> = {
  indigo: 'bg-[var(--accent-indigo)]',
  ok: 'bg-[var(--status-ok)]',
  warn: 'bg-[var(--status-warn)]',
  danger: 'bg-[var(--status-danger)]',
}

export function ProgressBar({
  value,
  max = 100,
  height = 3,
  tone = 'auto',
  indeterminate = false,
  label,
  className = '',
}: ProgressBarProps) {
  const safeMax = max > 0 ? max : 100
  const ratio = Number.isFinite(value) ? Math.min(1, Math.max(0, value / safeMax)) : 0
  const percent = ratio * 100

  const resolvedTone: Exclude<ProgressTone, 'auto'> =
    tone !== 'auto'
      ? tone
      : percent >= 92
        ? 'danger'
        : percent >= 75
          ? 'warn'
          : 'indigo'

  return (
    <div
      role="progressbar"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={safeMax}
      aria-valuenow={indeterminate ? undefined : Math.round(value)}
      className={`w-full overflow-hidden rounded-full bg-[var(--bg-surface-3)] ${className}`}
      style={{ height: `${height}px` }}
    >
      <div
        className={`h-full rounded-full transition-[width,background-color] duration-200 ease-out ${FILL_CLASSES[resolvedTone]} ${indeterminate ? 'w-1/3 animate-pulse' : ''}`}
        style={indeterminate ? undefined : { width: `${percent}%` }}
      />
    </div>
  )
}
