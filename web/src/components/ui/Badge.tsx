import type { ReactNode } from 'react'

export type BadgeTone = 'neutral' | 'indigo' | 'ok' | 'warn' | 'danger' | 'muted'

export type BadgeProps = {
  children: ReactNode
  tone?: BadgeTone
  dot?: boolean
  pulse?: boolean
  size?: 'xs' | 'sm'
  className?: string
  title?: string
}

const TONE_CLASSES: Record<BadgeTone, string> = {
  neutral:
    'bg-[var(--bg-surface-3)] text-[var(--text-primary)] border-[var(--border-default)]',
  muted:
    'bg-[var(--bg-surface-2)] text-[var(--text-secondary)] border-[var(--border-subtle)]',
  indigo:
    'bg-[color-mix(in_srgb,var(--accent-indigo)_14%,transparent)] text-[var(--badge-indigo-text)] border-[color-mix(in_srgb,var(--accent-indigo)_34%,transparent)]',
  ok: 'bg-[color-mix(in_srgb,var(--status-ok)_13%,transparent)] text-[var(--badge-ok-text)] border-[color-mix(in_srgb,var(--status-ok)_34%,transparent)]',
  warn: 'bg-[color-mix(in_srgb,var(--status-warn)_13%,transparent)] text-[var(--badge-warn-text)] border-[color-mix(in_srgb,var(--status-warn)_34%,transparent)]',
  danger:
    'bg-[color-mix(in_srgb,var(--status-danger)_13%,transparent)] text-[var(--badge-danger-text)] border-[color-mix(in_srgb,var(--status-danger)_36%,transparent)]',
}

const DOT_CLASSES: Record<BadgeTone, string> = {
  neutral: 'bg-[var(--text-secondary)]',
  muted: 'bg-[var(--text-muted)]',
  indigo: 'bg-[var(--accent-indigo)]',
  ok: 'bg-[var(--status-ok)]',
  warn: 'bg-[var(--status-warn)]',
  danger: 'bg-[var(--status-danger)]',
}

export function Badge({
  children,
  tone = 'neutral',
  dot = false,
  pulse = false,
  size = 'sm',
  className = '',
  title,
}: BadgeProps) {
  const sizeClass =
    size === 'xs'
      ? 'px-1.5 py-0.5 text-[10.5px] leading-tight gap-1'
      : 'px-2 py-0.5 text-[11.5px] leading-4 gap-1.5'

  return (
    <span
      title={title}
      className={`inline-flex items-center rounded-full border font-medium whitespace-nowrap select-none ${sizeClass} ${TONE_CLASSES[tone]} ${className}`}
    >
      {dot && (
        <span className="relative inline-flex h-1.5 w-1.5 shrink-0">
          {pulse && (
            <span
              className={`absolute inline-flex h-full w-full animate-ping rounded-full opacity-75 ${DOT_CLASSES[tone]}`}
            />
          )}
          <span className={`relative inline-flex h-1.5 w-1.5 rounded-full ${DOT_CLASSES[tone]}`} />
        </span>
      )}
      {children}
    </span>
  )
}
