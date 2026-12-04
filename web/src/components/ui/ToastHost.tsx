import { useEffect } from 'react'
import { createPortal } from 'react-dom'
import { create } from 'zustand'
import { AlertCircle, AlertTriangle, CheckCircle2, Info, X } from 'lucide-react'
import { UI_TEXT } from '../../i18n'

export type ToastTone = 'info' | 'ok' | 'warn' | 'danger'

export type ToastItem = {
  id: string
  message: string
  tone?: ToastTone
  durationMs?: number
}

type ToastStore = {
  items: ToastItem[]
  push: (message: string, opts?: { tone?: ToastTone; durationMs?: number; id?: string }) => string
  dismiss: (id: string) => void
  clear: () => void
}

let toastSeq = 0

export const useToastStore = create<ToastStore>((set) => ({
  items: [],
  push: (message, opts = {}) => {
    const id = opts.id ?? `toast-${++toastSeq}`
    const item: ToastItem = {
      id,
      message,
      tone: opts.tone ?? 'info',
      durationMs: opts.durationMs ?? 3800,
    }
    set((state) => ({
      items: [...state.items.filter((t) => t.id !== id), item].slice(-5),
    }))
    return id
  },
  dismiss: (id) => set((state) => ({ items: state.items.filter((t) => t.id !== id) })),
  clear: () => set({ items: [] }),
}))

export function pushToast(message: string, opts?: { tone?: ToastTone; durationMs?: number; id?: string }): string {
  return useToastStore.getState().push(message, opts)
}

export function dismissToast(id: string): void {
  useToastStore.getState().dismiss(id)
}

const TONE_STYLES: Record<ToastTone, { border: string; icon: typeof Info; iconColor: string }> = {
  info: {
    border: 'border-[var(--border-default)]',
    icon: Info,
    iconColor: 'text-[var(--accent-indigo)]',
  },
  ok: {
    border: 'border-[color-mix(in_srgb,var(--status-ok)_40%,var(--border-default))]',
    icon: CheckCircle2,
    iconColor: 'text-[var(--status-ok)]',
  },
  warn: {
    border: 'border-[color-mix(in_srgb,var(--status-warn)_42%,var(--border-default))]',
    icon: AlertTriangle,
    iconColor: 'text-[var(--status-warn)]',
  },
  danger: {
    border: 'border-[color-mix(in_srgb,var(--status-danger)_45%,var(--border-default))]',
    icon: AlertCircle,
    iconColor: 'text-[var(--status-danger)]',
  },
}

function ToastCard({ item, onDismiss }: { item: ToastItem; onDismiss: (id: string) => void }) {
  const tone = item.tone ?? 'info'
  const style = TONE_STYLES[tone]
  const Icon = style.icon
  const duration = item.durationMs ?? 3800

  useEffect(() => {
    if (duration <= 0) return
    const timer = window.setTimeout(() => onDismiss(item.id), duration)
    return () => window.clearTimeout(timer)
  }, [item.id, duration, onDismiss])

  return (
    <div
      role="status"
      aria-live={tone === 'danger' ? 'assertive' : 'polite'}
      className={`sbox-popover pointer-events-auto flex w-[340px] max-w-[calc(100vw-2rem)] items-start gap-2.5 px-3.5 py-2.5 text-[12.5px] text-[var(--text-primary)] ${style.border}`}
    >
      <Icon size={15} className={`mt-0.5 shrink-0 ${style.iconColor}`} />
      <p className="min-w-0 flex-1 leading-snug break-words">{item.message}</p>
      <button
        type="button"
        aria-label={UI_TEXT.close}
        onClick={() => onDismiss(item.id)}
        className="inline-grid h-5 w-5 shrink-0 place-items-center rounded text-[var(--text-muted)] hover:bg-[var(--bg-surface-2)] hover:text-[var(--text-primary)]"
      >
        <X size={13} />
      </button>
    </div>
  )
}

export type ToastHostProps = {
  /** 可选受控列表；不传时自动订阅全局 useToastStore */
  toasts?: readonly ToastItem[]
  onDismiss?: (id: string) => void
}

export function ToastHost({ toasts, onDismiss }: ToastHostProps = {}) {
  const storeItems = useToastStore((s) => s.items)
  const storeDismiss = useToastStore((s) => s.dismiss)
  const items = toasts ?? storeItems
  const handleDismiss = onDismiss ?? storeDismiss

  if (items.length === 0) return null

  return createPortal(
    <div className="pointer-events-none fixed right-4 bottom-4 z-[95] flex flex-col gap-2">
      {items.map((item) => (
        <ToastCard key={item.id} item={item} onDismiss={handleDismiss} />
      ))}
    </div>,
    document.body,
  )
}
