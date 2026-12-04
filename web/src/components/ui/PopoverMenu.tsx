import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { KeyboardEvent as ReactKeyboardEvent, ReactNode } from 'react'
import { createPortal } from 'react-dom'

export type PopoverMenuActionItem = {
  type?: 'item'
  id: string
  label: string
  description?: string
  icon?: ReactNode
  shortcut?: string
  disabled?: boolean
  disabledReason?: string
  danger?: boolean
  onSelect: () => void
}

export type PopoverMenuDivider = {
  type: 'divider'
  id?: string
}

export type PopoverMenuItem = PopoverMenuActionItem | PopoverMenuDivider

export type PopoverMenuProps = {
  trigger: ReactNode
  items: readonly PopoverMenuItem[]
  placement?: 'bottom' | 'top'
  align?: 'left' | 'right'
  disabled?: boolean
  ariaLabel?: string
  className?: string
  menuClassName?: string
}

export function PopoverMenu({
  trigger,
  items,
  placement = 'bottom',
  align = 'right',
  disabled = false,
  ariaLabel,
  className = '',
  menuClassName = '',
}: PopoverMenuProps) {
  const [open, setOpen] = useState(false)
  const [activeIndex, setActiveIndex] = useState(-1)
  const [menuPos, setMenuPos] = useState<{ top: number; left: number; ready: boolean }>({
    top: 0,
    left: 0,
    ready: false,
  })
  const containerRef = useRef<HTMLDivElement>(null)
  const triggerRef = useRef<HTMLDivElement>(null)
  const menuRef = useRef<HTMLDivElement>(null)
  const menuId = useId()

  const actionIndices = useMemo(() => {
    const indices: number[] = []
    items.forEach((item, idx) => {
      if (item.type !== 'divider' && !item.disabled) indices.push(idx)
    })
    return indices
  }, [items])

  const closeMenu = useCallback((restoreFocus = false) => {
    setOpen(false)
    setActiveIndex(-1)
    setMenuPos((prev) => ({ ...prev, ready: false }))
    if (restoreFocus) triggerRef.current?.focus()
  }, [])

  const updatePosition = useCallback(() => {
    const triggerEl = triggerRef.current
    const menuEl = menuRef.current
    if (!triggerEl || !menuEl) return
    const rect = triggerEl.getBoundingClientRect()
    const menuRect = menuEl.getBoundingClientRect()
    const gap = 6
    const pad = 8
    const vw = window.innerWidth
    const vh = window.innerHeight

    let resolvedPlacement = placement
    if (placement === 'bottom' && rect.bottom + gap + menuRect.height > vh - pad && rect.top - gap - menuRect.height >= pad) {
      resolvedPlacement = 'top'
    } else if (placement === 'top' && rect.top - gap - menuRect.height < pad && rect.bottom + gap + menuRect.height <= vh - pad) {
      resolvedPlacement = 'bottom'
    }

    const top =
      resolvedPlacement === 'top'
        ? Math.max(pad, rect.top - gap - menuRect.height)
        : Math.min(vh - menuRect.height - pad, rect.bottom + gap)

    let left = align === 'left' ? rect.left : rect.right - menuRect.width
    left = Math.max(pad, Math.min(vw - menuRect.width - pad, left))

    setMenuPos({ top, left, ready: true })
  }, [align, placement])

  useLayoutEffect(() => {
    if (!open) return
    updatePosition()
    const onWindowChange = () => updatePosition()
    window.addEventListener('resize', onWindowChange)
    window.addEventListener('scroll', onWindowChange, true)
    return () => {
      window.removeEventListener('resize', onWindowChange)
      window.removeEventListener('scroll', onWindowChange, true)
    }
  }, [open, updatePosition, items.length])

  useEffect(() => {
    if (!open) return
    const onPointerDown = (event: MouseEvent) => {
      const target = event.target as Node
      if (
        containerRef.current &&
        !containerRef.current.contains(target) &&
        (!menuRef.current || !menuRef.current.contains(target))
      ) {
        closeMenu()
      }
    }
    document.addEventListener('mousedown', onPointerDown)
    return () => document.removeEventListener('mousedown', onPointerDown)
  }, [open, closeMenu])

  const moveActive = (delta: 1 | -1) => {
    if (actionIndices.length === 0) return
    const pos = actionIndices.indexOf(activeIndex)
    const nextPos = pos < 0 ? (delta > 0 ? 0 : actionIndices.length - 1) : (pos + delta + actionIndices.length) % actionIndices.length
    setActiveIndex(actionIndices[nextPos]!)
  }

  const handleKeyDown = (event: ReactKeyboardEvent) => {
    if (disabled) return
    if (!open) {
      if (event.key === 'ArrowDown' || event.key === 'Enter' || event.key === ' ') {
        event.preventDefault()
        setOpen(true)
        setActiveIndex(actionIndices[0] ?? -1)
      }
      return
    }
    switch (event.key) {
      case 'Escape':
        event.preventDefault()
        event.stopPropagation()
        closeMenu(true)
        break
      case 'ArrowDown':
        event.preventDefault()
        moveActive(1)
        break
      case 'ArrowUp':
        event.preventDefault()
        moveActive(-1)
        break
      case 'Enter': {
        event.preventDefault()
        const target = items[activeIndex]
        if (target && target.type !== 'divider' && !target.disabled) {
          closeMenu()
          target.onSelect()
        }
        break
      }
      default:
        break
    }
  }

  return (
    <div ref={containerRef} className={`relative inline-block ${className}`} onKeyDown={handleKeyDown}>
      <div
        ref={triggerRef}
        role="button"
        tabIndex={disabled ? -1 : 0}
        aria-label={ariaLabel}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? menuId : undefined}
        aria-disabled={disabled || undefined}
        onClick={() => {
          if (disabled) return
          if (open) closeMenu()
          else {
            setOpen(true)
            setActiveIndex(actionIndices[0] ?? -1)
          }
        }}
        className={`inline-flex items-center ${disabled ? 'pointer-events-none opacity-45' : 'cursor-pointer'}`}
      >
        {trigger}
      </div>

      {open &&
        createPortal(
          <div
            ref={menuRef}
            id={menuId}
            role="menu"
            onKeyDown={handleKeyDown}
            className={`sbox-popover fixed z-[90] min-w-[220px] max-w-[min(310px,calc(100vw-16px))] max-h-[340px] overflow-y-auto p-1 ${menuClassName}`}
            style={{
              top: `${menuPos.top}px`,
              left: `${menuPos.left}px`,
              visibility: menuPos.ready ? 'visible' : 'hidden',
            }}
          >
            {items.map((item, idx) => {
              if (item.type === 'divider') {
                return (
                  <div
                    key={item.id ?? `divider-${idx}`}
                    role="separator"
                    className="my-1 h-px bg-[var(--border-subtle)]"
                  />
                )
              }
              const isActive = idx === activeIndex
              return (
                <button
                  key={item.id}
                  type="button"
                  role="menuitem"
                  disabled={item.disabled}
                  title={item.disabled ? item.disabledReason : undefined}
                  onMouseEnter={() => {
                    if (!item.disabled) setActiveIndex(idx)
                  }}
                  onClick={() => {
                    if (item.disabled) return
                    closeMenu()
                    item.onSelect()
                  }}
                  className={`flex w-full items-start gap-2 rounded-[6px] px-2.5 py-1.5 text-left transition-colors ${
                    item.danger
                      ? isActive
                        ? 'bg-[color-mix(in_srgb,var(--status-danger)_14%,transparent)] text-[var(--status-danger)]'
                        : 'text-[var(--status-danger)] hover:bg-[color-mix(in_srgb,var(--status-danger)_10%,transparent)]'
                      : isActive
                        ? 'bg-[var(--bg-surface-3)] text-[var(--text-primary)]'
                        : 'text-[var(--text-primary)] hover:bg-[var(--bg-surface-2)]'
                  } ${item.disabled ? 'opacity-45' : ''}`}
                >
                  {item.icon && (
                    <span
                      className={`mt-0.5 shrink-0 ${item.danger ? 'text-[var(--status-danger)]' : 'text-[var(--text-secondary)]'}`}
                    >
                      {item.icon}
                    </span>
                  )}
                  <div className="min-w-0 flex-1">
                    <div className="truncate text-[12.5px] font-medium" title={item.label}>
                      {item.label}
                    </div>
                    {item.description && (
                      <p className="mt-0.5 truncate text-[11px] leading-snug text-[var(--text-secondary)]" title={item.description}>
                        {item.description}
                      </p>
                    )}
                    {item.disabled && item.disabledReason && (
                      <p className="mt-0.5 text-[11px] leading-snug text-[var(--text-muted)]">
                        {item.disabledReason}
                      </p>
                    )}
                  </div>
                  {item.shortcut && <kbd className="sbox-kbd mt-0.5 shrink-0">{item.shortcut}</kbd>}
                </button>
              )
            })}
          </div>,
          document.body,
        )}
    </div>
  )
}
