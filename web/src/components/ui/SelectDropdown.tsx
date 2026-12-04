import { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react'
import type { KeyboardEvent as ReactKeyboardEvent, ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { Check, ChevronDown, Search } from 'lucide-react'
import { Badge } from './Badge'
import type { BadgeTone } from './Badge'
import { UI_TEXT } from '../../i18n'

export type SelectOptionBadge = string | { label: string; tone?: BadgeTone }

export type SelectOption<T extends string = string> = {
  value: T
  label: string
  description?: string
  icon?: ReactNode
  badges?: readonly SelectOptionBadge[]
  disabled?: boolean
  keywords?: readonly string[]
}

export type SelectDropdownProps<T extends string = string> = {
  value?: T | null
  options: readonly SelectOption<T>[]
  onChange: (value: T) => void
  placeholder?: string
  disabled?: boolean
  searchable?: boolean
  searchPlaceholder?: string
  emptyText?: string
  placement?: 'bottom' | 'top'
  align?: 'left' | 'right'
  fullWidth?: boolean
  ariaLabel?: string
  className?: string
  triggerClassName?: string
  menuClassName?: string
  renderTrigger?: (selected: SelectOption<T> | undefined, open: boolean) => ReactNode
}

export function SelectDropdown<T extends string = string>({
  value,
  options,
  onChange,
  placeholder = '请选择…',
  disabled = false,
  searchable = false,
  searchPlaceholder = UI_TEXT.search,
  emptyText = UI_TEXT.emptySearch,
  placement = 'bottom',
  align = 'left',
  fullWidth = false,
  ariaLabel,
  className = '',
  triggerClassName = '',
  menuClassName = '',
  renderTrigger,
}: SelectDropdownProps<T>) {
  const [open, setOpen] = useState(false)
  const [query, setQuery] = useState('')
  const [activeIndex, setActiveIndex] = useState(-1)
  const [menuPos, setMenuPos] = useState<{
    top: number
    left: number
    minWidth: number
    ready: boolean
  }>({ top: 0, left: 0, minWidth: 220, ready: false })

  const containerRef = useRef<HTMLDivElement>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const menuRef = useRef<HTMLDivElement>(null)
  const searchInputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)
  const listboxId = useId()

  const selected = useMemo(
    () => options.find((opt) => opt.value === value),
    [options, value],
  )

  const filtered = useMemo(() => {
    const q = query.trim().toLowerCase()
    if (!q) return options
    return options.filter((opt) => {
      if (opt.label.toLowerCase().includes(q)) return true
      if (opt.value.toLowerCase().includes(q)) return true
      if (opt.description?.toLowerCase().includes(q)) return true
      if (opt.keywords?.some((kw) => kw.toLowerCase().includes(q))) return true
      if (
        opt.badges?.some((b) =>
          (typeof b === 'string' ? b : b.label).toLowerCase().includes(q),
        )
      ) {
        return true
      }
      return false
    })
  }, [options, query])

  const findNextEnabled = (start: number, step: 1 | -1): number => {
    if (filtered.length === 0) return -1
    let idx = start
    for (let i = 0; i < filtered.length; i++) {
      idx = (idx + step + filtered.length) % filtered.length
      if (!filtered[idx]?.disabled) return idx
    }
    return -1
  }

  const openMenu = () => {
    if (disabled) return
    setOpen(true)
    setQuery('')
    const selectedIdx = options.findIndex((opt) => opt.value === value && !opt.disabled)
    if (selectedIdx >= 0) {
      setActiveIndex(selectedIdx)
    } else {
      setActiveIndex(options.findIndex((opt) => !opt.disabled))
    }
  }

  const closeMenu = useCallback((restoreFocus = false) => {
    setOpen(false)
    setQuery('')
    setActiveIndex(-1)
    setMenuPos((prev) => ({ ...prev, ready: false }))
    if (restoreFocus) triggerRef.current?.focus()
  }, [])

  const selectOption = (opt: SelectOption<T>) => {
    if (opt.disabled) return
    onChange(opt.value)
    closeMenu(true)
  }

  const updatePosition = useCallback(() => {
    const trigger = triggerRef.current
    const menu = menuRef.current
    if (!trigger || !menu) return
    const rect = trigger.getBoundingClientRect()
    const menuRect = menu.getBoundingClientRect()
    const gap = 5
    const pad = 8
    const vw = window.innerWidth
    const vh = window.innerHeight

    const minWidth = Math.max(rect.width, 180)
    const width = Math.max(menuRect.width, minWidth)
    const height = menuRect.height

    let resolvedPlacement = placement
    if (placement === 'bottom' && rect.bottom + gap + height > vh - pad && rect.top - gap - height >= pad) {
      resolvedPlacement = 'top'
    } else if (placement === 'top' && rect.top - gap - height < pad && rect.bottom + gap + height <= vh - pad) {
      resolvedPlacement = 'bottom'
    }

    const top =
      resolvedPlacement === 'top'
        ? Math.max(pad, rect.top - gap - height)
        : Math.min(vh - height - pad, rect.bottom + gap)

    let left = align === 'right' ? rect.right - width : rect.left
    left = Math.max(pad, Math.min(vw - width - pad, left))

    setMenuPos({ top, left, minWidth, ready: true })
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
  }, [open, updatePosition, filtered.length])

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

  useEffect(() => {
    if (open && searchable) {
      requestAnimationFrame(() => searchInputRef.current?.focus())
    }
  }, [open, searchable])

  useEffect(() => {
    if (!open) return
    if (activeIndex < 0 || activeIndex >= filtered.length || filtered[activeIndex]?.disabled) {
      setActiveIndex(filtered.findIndex((opt) => !opt.disabled))
    }
  }, [open, filtered, activeIndex])

  useEffect(() => {
    if (!open || activeIndex < 0) return
    const item = listRef.current?.querySelector<HTMLElement>(`[data-option-index="${activeIndex}"]`)
    item?.scrollIntoView({ block: 'nearest' })
  }, [open, activeIndex])

  const handleKeyDown = (event: ReactKeyboardEvent) => {
    if (disabled) return
    if (!open) {
      if (event.key === 'Enter' || event.key === ' ' || event.key === 'ArrowDown' || event.key === 'ArrowUp') {
        event.preventDefault()
        openMenu()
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
        setActiveIndex((prev) => findNextEnabled(prev, 1))
        break
      case 'ArrowUp':
        event.preventDefault()
        setActiveIndex((prev) => findNextEnabled(prev < 0 ? 0 : prev, -1))
        break
      case 'Home':
        event.preventDefault()
        setActiveIndex(filtered.findIndex((opt) => !opt.disabled))
        break
      case 'End': {
        event.preventDefault()
        let last = -1
        for (let i = filtered.length - 1; i >= 0; i--) {
          if (!filtered[i]?.disabled) {
            last = i
            break
          }
        }
        setActiveIndex(last)
        break
      }
      case 'Enter':
        event.preventDefault()
        if (activeIndex >= 0 && filtered[activeIndex] && !filtered[activeIndex].disabled) {
          selectOption(filtered[activeIndex])
        }
        break
      default:
        break
    }
  }

  return (
    <div
      ref={containerRef}
      className={`relative ${fullWidth ? 'block w-full' : 'inline-block'} ${className}`}
      onKeyDown={handleKeyDown}
    >
      <button
        ref={triggerRef}
        type="button"
        disabled={disabled}
        aria-label={ariaLabel}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-controls={open ? listboxId : undefined}
        onClick={() => (open ? closeMenu() : openMenu())}
        className={
          renderTrigger
            ? `inline-flex items-center ${fullWidth ? 'w-full justify-between' : ''} ${triggerClassName}`
            : `inline-flex h-8 ${fullWidth ? 'w-full' : ''} items-center justify-between gap-2 rounded-[6px] border border-[var(--border-default)] bg-[var(--bg-canvas)] px-2.5 text-[12.5px] text-[var(--text-primary)] hover:border-[var(--border-strong)] hover:bg-[var(--bg-surface-2)] ${
                open ? 'border-[var(--accent-indigo)]' : ''
              } ${triggerClassName}`
        }
      >
        {renderTrigger ? (
          renderTrigger(selected, open)
        ) : (
          <>
            <span className="inline-flex min-w-0 items-center gap-1.5 truncate">
              {selected?.icon && <span className="shrink-0 text-[var(--text-secondary)]">{selected.icon}</span>}
              <span className={`truncate ${selected ? 'text-[var(--text-primary)]' : 'text-[var(--text-muted)]'}`}>
                {selected ? selected.label : placeholder}
              </span>
            </span>
            <ChevronDown
              size={13}
              className={`shrink-0 text-[var(--text-muted)] transition-transform duration-150 ${open ? 'rotate-180' : ''}`}
            />
          </>
        )}
      </button>

      {open &&
        createPortal(
          <div
            ref={menuRef}
            onKeyDown={handleKeyDown}
            className={`sbox-popover fixed z-[90] max-w-[min(360px,calc(100vw-16px))] overflow-hidden ${menuClassName}`}
            style={{
              top: `${menuPos.top}px`,
              left: `${menuPos.left}px`,
              minWidth: `${menuPos.minWidth}px`,
              visibility: menuPos.ready ? 'visible' : 'hidden',
            }}
          >
            {searchable && (
              <div className="flex items-center gap-2 border-b border-[var(--border-subtle)] px-2.5 py-2">
                <Search size={13} className="shrink-0 text-[var(--text-muted)]" />
                <input
                  ref={searchInputRef}
                  type="text"
                  value={query}
                  onChange={(e) => setQuery(e.target.value)}
                  placeholder={searchPlaceholder}
                  className="w-full bg-transparent text-[12.5px] text-[var(--text-primary)] placeholder:text-[var(--text-muted)] focus:outline-none"
                />
              </div>
            )}
            <div
              ref={listRef}
              id={listboxId}
              role="listbox"
              className="max-h-[272px] overflow-y-auto p-1"
            >
              {filtered.length === 0 ? (
                <div className="px-3 py-5 text-center text-[12px] text-[var(--text-muted)]">
                  {emptyText}
                </div>
              ) : (
                filtered.map((opt, idx) => {
                  const isSelected = opt.value === value
                  const isActive = idx === activeIndex
                  return (
                    <button
                      key={opt.value}
                      type="button"
                      role="option"
                      aria-selected={isSelected}
                      disabled={opt.disabled}
                      data-option-index={idx}
                      onMouseEnter={() => {
                        if (!opt.disabled) setActiveIndex(idx)
                      }}
                      onClick={() => selectOption(opt)}
                      className={`flex w-full items-start gap-2 rounded-[6px] px-2.5 py-1.5 text-left transition-colors ${
                        isActive
                          ? 'bg-[var(--bg-surface-3)] text-[var(--text-primary)]'
                          : 'text-[var(--text-primary)] hover:bg-[var(--bg-surface-2)]'
                      } ${opt.disabled ? 'opacity-45' : ''}`}
                    >
                      {opt.icon && (
                        <span className="mt-0.5 shrink-0 text-[var(--text-secondary)]">{opt.icon}</span>
                      )}
                      <div className="min-w-0 flex-1">
                        <div className="flex items-center gap-1.5">
                          <span className="min-w-0 truncate text-[12.5px] font-medium" title={opt.label}>
                            {opt.label}
                          </span>
                          {opt.badges && opt.badges.length > 0 && (
                            <span className="flex shrink-0 items-center gap-1">
                              {opt.badges.map((badge, bIdx) => {
                                const label = typeof badge === 'string' ? badge : badge.label
                                const tone = typeof badge === 'string' ? 'muted' : (badge.tone ?? 'muted')
                                return (
                                  <Badge key={`${label}-${bIdx}`} size="xs" tone={tone}>
                                    {label}
                                  </Badge>
                                )
                              })}
                            </span>
                          )}
                        </div>
                        {opt.description && (
                          <p
                            className="mt-0.5 truncate text-[11px] leading-snug text-[var(--text-secondary)]"
                            title={opt.description}
                          >
                            {opt.description}
                          </p>
                        )}
                      </div>
                      <span className="mt-0.5 flex h-4 w-4 shrink-0 items-center justify-center text-[var(--accent-indigo)]">
                        {isSelected && <Check size={13} />}
                      </span>
                    </button>
                  )
                })
              )}
            </div>
          </div>,
          document.body,
        )}
    </div>
  )
}
