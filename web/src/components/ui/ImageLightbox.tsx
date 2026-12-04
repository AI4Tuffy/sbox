import { useEffect, useState } from 'react'
import { createPortal } from 'react-dom'
import { Download, X, ZoomIn, ZoomOut } from 'lucide-react'
import { UI_TEXT } from '../../i18n'

export type ImageLightboxProps = {
  src: string | null
  alt?: string
  filename?: string
  onClose: () => void
}

export function ImageLightbox({ src, alt = '图片预览', filename, onClose }: ImageLightboxProps) {
  const [zoomed, setZoomed] = useState(false)

  useEffect(() => {
    setZoomed(false)
  }, [src])

  useEffect(() => {
    if (!src) return
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        event.stopPropagation()
        onClose()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [src, onClose])

  if (!src) return null

  return createPortal(
    <div
      role="dialog"
      aria-modal="true"
      aria-label={filename ?? alt}
      className="fixed inset-0 z-[85] flex flex-col bg-black/80 backdrop-blur-sm"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) onClose()
      }}
    >
      <div className="flex shrink-0 items-center justify-between gap-3 border-b border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/95 px-4 py-2">
        <span className="numeric truncate text-[12px] text-[var(--text-secondary)]">
          {filename ?? alt}
        </span>
        <div className="flex items-center gap-1.5">
          <button
            type="button"
            onClick={() => setZoomed((z) => !z)}
            title={zoomed ? '适应窗口' : '放大查看'}
            className="sbox-btn !h-7 !px-2.5 !text-[12px]"
          >
            {zoomed ? <ZoomOut size={13} /> : <ZoomIn size={13} />}
            <span>{zoomed ? '还原' : '放大'}</span>
          </button>
          <a
            href={src}
            download={filename || true}
            className="sbox-btn !h-7 !px-2.5 !text-[12px] no-underline"
          >
            <Download size={13} />
            <span>{UI_TEXT.download}</span>
          </a>
          <button
            type="button"
            aria-label={UI_TEXT.close}
            onClick={onClose}
            className="sbox-icon-btn !h-7 !w-7"
          >
            <X size={15} />
          </button>
        </div>
      </div>

      <div
        className="flex min-h-0 flex-1 items-center justify-center overflow-auto p-6"
        onMouseDown={(event) => {
          if (event.target === event.currentTarget) onClose()
        }}
      >
        <img
          src={src}
          alt={alt}
          onClick={() => setZoomed((z) => !z)}
          className={
            zoomed
              ? 'max-w-none cursor-zoom-out rounded-lg shadow-xl'
              : 'max-h-full max-w-full cursor-zoom-in rounded-lg object-contain shadow-xl'
          }
        />
      </div>
    </div>,
    document.body,
  )
}
