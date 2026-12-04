import { useState } from 'react'
import type { ReactNode } from 'react'
import { AlertTriangle } from 'lucide-react'
import { Modal } from './Modal'
import { UI_TEXT } from '../../i18n'

export type ConfirmModalProps = {
  open: boolean
  title: string
  description?: ReactNode
  confirmLabel?: string
  cancelLabel?: string
  danger?: boolean
  busy?: boolean
  onConfirm: () => void | Promise<void>
  onCancel: () => void
}

export function ConfirmModal({
  open,
  title,
  description,
  confirmLabel = UI_TEXT.confirm,
  cancelLabel = UI_TEXT.cancel,
  danger = false,
  busy = false,
  onConfirm,
  onCancel,
}: ConfirmModalProps) {
  const [submitting, setSubmitting] = useState(false)
  const pending = busy || submitting

  const handleConfirm = async () => {
    if (pending) return
    setSubmitting(true)
    try {
      await onConfirm()
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Modal
      open={open}
      onClose={() => {
        if (!pending) onCancel()
      }}
      size="sm"
      closeOnBackdrop={!pending}
      closeOnEsc={!pending}
      hideCloseButton={pending}
      title={
        <span className="inline-flex items-center gap-2">
          {danger && <AlertTriangle size={15} className="shrink-0 text-[var(--status-danger)]" />}
          <span>{title}</span>
        </span>
      }
      footer={
        <>
          <button type="button" disabled={pending} onClick={onCancel} className="sbox-btn">
            {cancelLabel}
          </button>
          <button
            type="button"
            disabled={pending}
            onClick={() => void handleConfirm()}
            className={
              danger
                ? 'sbox-btn !border-[var(--status-danger)] !bg-[var(--status-danger)] !text-white hover:brightness-110'
                : 'sbox-btn sbox-btn-primary'
            }
          >
            {pending ? UI_TEXT.loading : confirmLabel}
          </button>
        </>
      }
    >
      {description && (
        <div className="text-[13px] leading-relaxed text-[var(--text-secondary)]">{description}</div>
      )}
    </Modal>
  )
}
