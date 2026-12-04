import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react'
import type { ReactNode } from 'react'
import { createPortal } from 'react-dom'

export type TooltipPlacement = 'top' | 'bottom' | 'left' | 'right'

export type TooltipProps = {
  content: ReactNode
  children: ReactNode
  placement?: TooltipPlacement
  delayMs?: number
  disabled?: boolean
  className?: string
}

export function Tooltip({
  content,
  children,
  placement = 'top',
  delayMs = 220,
  disabled = false,
  className = '',
}: TooltipProps) {
  const [open, setOpen] = useState(false)
  const [style, setStyle] = useState<{ top: number; left: number; visibility: 'hidden' | 'visible' } | null>(null)
  const anchorRef = useRef<HTMLSpanElement>(null)
  const tipRef = useRef<HTMLDivElement>(null)
  const timerRef = useRef<number | undefined>(undefined)
  const tooltipId = useId()

  const clearTimer = () => {
    if (timerRef.current !== undefined) {
      window.clearTimeout(timerRef.current)
      timerRef.current = undefined
    }
  }

  const handleOpen = () => {
    if (disabled || !content) return
    clearTimer()
    timerRef.current = window.setTimeout(() => {
      setStyle({ top: 0, left: 0, visibility: 'hidden' })
      setOpen(true)
    }, delayMs)
  }

  const handleClose = () => {
    clearTimer()
    setOpen(false)
    setStyle(null)
  }

  useLayoutEffect(() => {
    if (!open || !anchorRef.current || !tipRef.current) return
    const rect = anchorRef.current.getBoundingClientRect()
    const tip = tipRef.current.getBoundingClientRect()
    const gap = 7
    const pad = 8
    const vw = window.innerWidth
    const vh = window.innerHeight

    let resolved = placement
    if (placement === 'top' && rect.top - tip.height - gap < pad) resolved = 'bottom'
    else if (placement === 'bottom' && rect.bottom + tip.height + gap > vh - pad) resolved = 'top'
    else if (placement === 'left' && rect.left - tip.width - gap < pad) resolved = 'right'
    else if (placement === 'right' && rect.right + tip.width + gap > vw - pad) resolved = 'left'

    let top = 0
    let left = 0
    switch (resolved) {
      case 'bottom':
        top = rect.bottom + gap
        left = rect.left + rect.width / 2 - tip.width / 2
        break
      case 'left':
        top = rect.top + rect.height / 2 - tip.height / 2
        left = rect.left - tip.width - gap
        break
      case 'right':
        top = rect.top + rect.height / 2 - tip.height / 2
        left = rect.right + gap
        break
      case 'top':
      default:
        top = rect.top - tip.height - gap
        left = rect.left + rect.width / 2 - tip.width / 2
        break
    }

    left = Math.max(pad, Math.min(vw - tip.width - pad, left))
    top = Math.max(pad, Math.min(vh - tip.height - pad, top))
    setStyle({ top, left, visibility: 'visible' })
  }, [open, placement, content])

  useEffect(() => () => clearTimer(), [])

  return (
    <>
      <span
        ref={anchorRef}
        aria-describedby={open ? tooltipId : undefined}
        onMouseEnter={handleOpen}
        onMouseLeave={handleClose}
        onMouseDown={handleClose}
        onFocus={handleOpen}
        onBlur={handleClose}
        className={`inline-flex ${className}`}
      >
        {children}
      </span>
      {open && content &&
        createPortal(
          <div
            ref={tipRef}
            id={tooltipId}
            role="tooltip"
            className="pointer-events-none fixed z-[95] max-w-[260px] rounded-[6px] border border-[var(--border-default)] bg-[var(--bg-elevated)] px-2.5 py-1 text-[11.5px] leading-snug text-[var(--text-primary)]"
            style={{
              top: `${style?.top ?? 0}px`,
              left: `${style?.left ?? 0}px`,
              visibility: style?.visibility ?? 'hidden',
              boxShadow: 'var(--shadow-popover)',
            }}
          >
            {content}
          </div>,
          document.body,
        )}
    </>
  )
}
