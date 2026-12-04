import DOMPurify from 'dompurify'
import {
  ArrowUpLeft,
  Check,
  Copy,
  Download,
  Eye,
  FileCode2,
  FileText,
  Folder,
  FolderUp,
  LoaderCircle,
  Package,
  RefreshCw,
} from 'lucide-react'
import { useEffect, useMemo, useRef, useState } from 'react'
import { bytes, errorMessage, json, request, taskPath } from './api'
import { Badge, Modal, Tooltip, pushToast } from './components/ui'
import { detectLanguageFromFilename, highlightCode } from './highlight'
import { deliverableKindLabel, reportStatusLabel } from './i18n'

type Deliverable = {
  deliverable_id: string
  name: string
  kind: string
  summary: string
  size_bytes: number
  sha256: string
}

type Report = {
  id: string
  status: string
  summary: string
  deliverable_ids: string[]
}

type Entry = {
  name: string
  directory: boolean
  size_bytes: number
}

function reportTone(status: string): 'ok' | 'warn' | 'danger' | 'muted' {
  switch (status.toLowerCase()) {
    case 'success':
      return 'ok'
    case 'partial':
      return 'warn'
    case 'blocked':
    case 'failed':
      return 'danger'
    default:
      return 'muted'
  }
}

export function Files({
  task,
  version,
  deliverablesVersion,
  reportsVersion,
}: {
  task: string
  version: number
  deliverablesVersion: number
  reportsVersion: number
}) {
  const [path, setPath] = useState('')
  const [reload, setReload] = useState(0)
  const [error, setError] = useState('')
  const [uploading, setUploading] = useState(false)
  const [files, setFiles] = useState<Entry[]>([])
  const [outputs, setOutputs] = useState<Deliverable[]>([])
  const [reports, setReports] = useState<Report[]>([])
  const [preview, setPreview] = useState<{ title: string; subtitle?: string; text: string; downloadUrl: string } | null>(null)
  const [previewLoading, setPreviewLoading] = useState(false)
  const [copiedPreview, setCopiedPreview] = useState(false)
  const copyTimerRef = useRef<number | undefined>(undefined)
  const fileInputRef = useRef<HTMLInputElement>(null)

  const deliverableMap = useMemo(
    () => new Map(outputs.map((d) => [d.deliverable_id, d])),
    [outputs],
  )

  useEffect(() => {
    setPath('')
  }, [task])

  useEffect(
    () => () => {
      if (copyTimerRef.current !== undefined) window.clearTimeout(copyTimerRef.current)
    },
    [],
  )

  useEffect(() => {
    const ac = new AbortController()
    void Promise.all([
      json<Deliverable[]>(taskPath(task, 'deliverables'), { signal: ac.signal }),
      json<Report[]>(taskPath(task, 'reports'), { signal: ac.signal }),
    ]).then(
      ([d, r]) => {
        setOutputs(d)
        setReports(r)
      },
      (e) => {
        if (!ac.signal.aborted) setError(errorMessage(e))
      },
    )
    return () => ac.abort()
  }, [task, version, deliverablesVersion, reportsVersion, reload])

  useEffect(() => {
    const ac = new AbortController()
    setError('')
    void json<Entry[]>(taskPath(task, `files?path=${encodeURIComponent(path || '.')}`), { signal: ac.signal }).then(
      (list) => {
        const sorted = [...list].sort((a, b) => {
          if (a.directory !== b.directory) return a.directory ? -1 : 1
          return a.name.localeCompare(b.name)
        })
        setFiles(sorted)
      },
      (e) => {
        if (!ac.signal.aborted) setError(errorMessage(e))
      },
    )
    return () => ac.abort()
  }, [task, path, version, reload])

  const openDeliverablePreview = async (d: Deliverable) => {
    const resource = taskPath(task, `deliverables/${encodeURIComponent(d.deliverable_id)}`)
    const downloadUrl = `/api/v1${resource}?download=1`
    if (d.kind.toLowerCase() === 'binary') {
      pushToast('二进制产物不支持文本预览，请直接下载查看', { tone: 'info' })
      return
    }
    setPreviewLoading(true)
    setCopiedPreview(false)
    try {
      const resp = await request(`${resource}?offset=0&limit=65536`)
      const text = await resp.text()
      setPreview({
        title: d.name,
        subtitle: `${deliverableKindLabel(d.kind)} · ${bytes(d.size_bytes)}`,
        text,
        downloadUrl,
      })
    } catch (e) {
      pushToast(`预览失败：${errorMessage(e)}`, { tone: 'danger' })
    } finally {
      setPreviewLoading(false)
    }
  }

  const openWorkspaceFilePreview = async (entry: Entry) => {
    const relPath = path ? `${path}/${entry.name}` : entry.name
    const encodedPath = relPath
      .split('/')
      .map((seg) => encodeURIComponent(seg))
      .join('/')
    const resource = taskPath(task, `artifacts/${encodedPath}`)
    const downloadUrl = `/api/v1${resource}?download=1`
    setPreviewLoading(true)
    setCopiedPreview(false)
    try {
      const resp = await request(`${resource}?offset=0&limit=65536`)
      const text = await resp.text()
      setPreview({
        title: entry.name,
        subtitle: `/workspace/${relPath} · ${bytes(entry.size_bytes)}`,
        text,
        downloadUrl,
      })
    } catch (e) {
      pushToast(`读取文件失败：${errorMessage(e)}`, { tone: 'danger' })
    } finally {
      setPreviewLoading(false)
    }
  }

  const handleUpload = async (selected: File[]) => {
    if (!selected.length) return
    setUploading(true)
    setError('')
    try {
      for (const file of selected) {
        const form = new FormData()
        form.append('file', file)
        await request(taskPath(task, 'import?overwrite=1'), { method: 'POST', body: form })
      }
      pushToast(`已导入 ${selected.length} 个文件到 /workspace/src`, { tone: 'ok' })
      setPath('src')
      setReload((n) => n + 1)
    } catch (e) {
      const msg = errorMessage(e)
      setError(msg)
      pushToast(`上传失败：${msg}`, { tone: 'danger' })
    } finally {
      setUploading(false)
    }
  }

  const copyText = (text: string, label: string, markPreview = false) => {
    void navigator.clipboard.writeText(text).then(
      () => {
        if (markPreview) {
          setCopiedPreview(true)
          if (copyTimerRef.current !== undefined) window.clearTimeout(copyTimerRef.current)
          copyTimerRef.current = window.setTimeout(() => setCopiedPreview(false), 1500)
        } else {
          pushToast(`已复制${label}`, { tone: 'ok', durationMs: 2000 })
        }
      },
      () => pushToast('复制失败，请检查剪贴板权限', { tone: 'danger' }),
    )
  }

  const previewRender = useMemo(() => {
    if (!preview) return null
    const lang = detectLanguageFromFilename(preview.title)
    const { html, language } = highlightCode(preview.text, lang, 65_536)
    const lineCount = preview.text ? preview.text.split('\n').length : 0
    return {
      safeHtml: DOMPurify.sanitize(html),
      language: language ?? 'text',
      lineCount,
    }
  }, [preview])

  return (
    <div className="flex h-full min-h-0 flex-col overflow-y-auto px-3.5 py-3 text-[12.5px]">
      {error && (
        <div className="mb-3 rounded-[6px] border border-[color-mix(in_srgb,var(--status-danger)_40%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-danger)_10%,transparent)] px-3 py-2 text-[12px] text-[var(--status-danger)]">
          {error}
        </div>
      )}

      {/* 1. 交付产物 */}
      <section className="mb-5">
        <div className="mb-2 flex items-center justify-between">
          <h3 className="flex items-center gap-1.5 text-[11.5px] font-semibold tracking-wide text-[var(--text-secondary)]">
            <Package size={13} />
            <span>交付产物</span>
            <span className="numeric text-[11px] font-normal text-[var(--text-muted)]">({outputs.length})</span>
          </h3>
          {previewLoading && <LoaderCircle size={12} className="spin text-[var(--accent-indigo)]" />}
        </div>

        {outputs.length === 0 ? (
          <div className="rounded-[8px] border border-dashed border-[var(--border-subtle)] px-3 py-3.5 text-center text-[12px] text-[var(--text-muted)]">
            暂无归档交付产物
          </div>
        ) : (
          <div className="flex flex-col gap-1.5">
            {outputs.map((d) => {
              const resource = taskPath(task, `deliverables/${encodeURIComponent(d.deliverable_id)}`)
              return (
                <div
                  key={d.deliverable_id}
                  className="flex items-start justify-between gap-2 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/55 p-2.5 transition-colors hover:border-[var(--border-default)]"
                >
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-1.5">
                      <span className="truncate font-medium text-[var(--text-primary)]" title={d.name}>
                        {d.name}
                      </span>
                      <Badge size="xs" tone="indigo">
                        {deliverableKindLabel(d.kind)}
                      </Badge>
                    </div>
                    <div className="mt-0.5 truncate text-[11px] text-[var(--text-muted)]" title={d.summary}>
                      <span className="numeric">{bytes(d.size_bytes)}</span>
                      {d.summary && <span className="ml-1.5 text-[var(--text-secondary)]">· {d.summary}</span>}
                    </div>
                  </div>
                  <div className="flex shrink-0 items-center gap-0.5">
                    {d.kind.toLowerCase() !== 'binary' && (
                      <Tooltip content="预览内容">
                        <button
                          type="button"
                          className="sbox-icon-btn !h-6.5 !w-6.5"
                          aria-label={`预览 ${d.name}`}
                          onClick={() => void openDeliverablePreview(d)}
                        >
                          <Eye size={13} />
                        </button>
                      </Tooltip>
                    )}
                    <Tooltip content="下载产物">
                      <a
                        className="sbox-icon-btn !h-6.5 !w-6.5"
                        href={`/api/v1${resource}?download=1`}
                        download={d.name}
                        aria-label={`下载 ${d.name}`}
                      >
                        <Download size={13} />
                      </a>
                    </Tooltip>
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </section>

      {/* 2. 结项汇报 */}
      <section className="mb-5">
        <h3 className="mb-2 flex items-center gap-1.5 text-[11.5px] font-semibold tracking-wide text-[var(--text-secondary)]">
          <FileText size={13} />
          <span>执行汇报</span>
          <span className="numeric text-[11px] font-normal text-[var(--text-muted)]">({reports.length})</span>
        </h3>

        {reports.length === 0 ? (
          <div className="rounded-[8px] border border-dashed border-[var(--border-subtle)] px-3 py-3 text-center text-[12px] text-[var(--text-muted)]">
            暂无子会话汇报
          </div>
        ) : (
          <div className="flex flex-col gap-2">
            {reports.map((r) => (
              <div
                key={r.id}
                className="rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-2)]/50 p-2.5"
              >
                <div className="mb-1 flex items-center gap-2">
                  <Badge size="xs" tone={reportTone(r.status)}>
                    {reportStatusLabel(r.status)}
                  </Badge>
                </div>
                <p className="text-[12px] leading-relaxed text-[var(--text-primary)]">{r.summary}</p>
                {r.deliverable_ids && r.deliverable_ids.length > 0 && (
                  <div className="mt-2 flex flex-wrap gap-1.5">
                    {r.deliverable_ids.map((did) => {
                      const d = deliverableMap.get(did)
                      return (
                        <button
                          type="button"
                          key={did}
                          onClick={() => {
                            if (d) {
                              void openDeliverablePreview(d)
                            } else {
                              window.open(
                                `/api/v1${taskPath(task, `deliverables/${encodeURIComponent(did)}`)}?download=1`,
                                '_blank',
                              )
                            }
                          }}
                          className="inline-flex items-center gap-1 rounded-[6px] border border-[var(--border-default)] bg-[var(--bg-canvas)] px-2 py-0.5 text-[11px] text-[var(--accent-indigo)] hover:border-[var(--accent-indigo)]"
                        >
                          <Package size={11} />
                          <span className="max-w-[160px] truncate">{d?.name ?? did}</span>
                        </button>
                      )
                    })}
                  </div>
                )}
              </div>
            ))}
          </div>
        )}
      </section>

      {/* 3. 工作区文件树 */}
      <section className="flex-1">
        <div className="mb-2 flex items-center justify-between gap-2">
          <h3 className="flex items-center gap-1.5 text-[11.5px] font-semibold tracking-wide text-[var(--text-secondary)]">
            <Folder size={13} />
            <span>工作区文件</span>
          </h3>
          <div className="flex items-center gap-1">
            <Tooltip content="刷新目录">
              <button
                type="button"
                className="sbox-icon-btn !h-6 !w-6"
                onClick={() => setReload((n) => n + 1)}
                aria-label="刷新文件列表"
              >
                <RefreshCw size={12} />
              </button>
            </Tooltip>
            <button
              type="button"
              disabled={uploading}
              onClick={() => fileInputRef.current?.click()}
              className="sbox-btn !h-6 !px-2 !text-[11px]"
            >
              <FolderUp size={12} />
              <span>{uploading ? '上传中…' : '上传到 src'}</span>
            </button>
            <input
              ref={fileInputRef}
              type="file"
              multiple
              className="hidden"
              onChange={(e) => {
                const list = Array.from(e.target.files ?? [])
                e.target.value = ''
                if (list.length) void handleUpload(list)
              }}
            />
          </div>
        </div>

        <div className="mb-2 flex items-center justify-between gap-2 rounded-[6px] border border-[var(--border-subtle)] bg-[var(--bg-canvas)] px-2.5 py-1.5">
          <code className="numeric truncate text-[11.5px] text-[var(--text-secondary)]" title={`/workspace/${path}`}>
            /workspace/{path}
          </code>
          {path && (
            <button
              type="button"
              onClick={() => setPath(path.split('/').slice(0, -1).join('/'))}
              className="inline-flex shrink-0 items-center gap-1 text-[11px] text-[var(--accent-indigo)] hover:underline"
            >
              <ArrowUpLeft size={12} />
              <span>上级</span>
            </button>
          )}
        </div>

        {files.length === 0 ? (
          <div className="rounded-[8px] border border-dashed border-[var(--border-subtle)] px-3 py-4 text-center text-[12px] text-[var(--text-muted)]">
            当前目录为空
          </div>
        ) : (
          <div className="divide-y divide-[var(--border-subtle)] overflow-hidden rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-canvas)]">
            {files.map((f) => {
              const relPath = path ? `${path}/${f.name}` : f.name
              const encodedPath = relPath
                .split('/')
                .map((seg) => encodeURIComponent(seg))
                .join('/')
              const downloadUrl = `/api/v1${taskPath(task, `artifacts/${encodedPath}`)}?download=1`

              if (f.directory) {
                return (
                  <button
                    type="button"
                    key={f.name}
                    onClick={() => setPath(relPath)}
                    className="flex w-full items-center gap-2 px-2.5 py-1.5 text-left hover:bg-[var(--bg-surface-2)]"
                  >
                    <Folder size={13} className="shrink-0 text-[var(--accent-indigo)]" />
                    <span className="truncate text-[12.5px] text-[var(--text-primary)]" title={f.name}>
                      {f.name}/
                    </span>
                  </button>
                )
              }

              return (
                <div
                  key={f.name}
                  className="group flex items-center justify-between gap-2 px-2.5 py-1.5 hover:bg-[var(--bg-surface-2)]"
                >
                  <button
                    type="button"
                    onClick={() => void openWorkspaceFilePreview(f)}
                    className="flex min-w-0 flex-1 items-center gap-2 text-left"
                    title="点击预览文件内容"
                  >
                    <FileCode2 size={13} className="shrink-0 text-[var(--text-muted)]" />
                    <span className="truncate text-[12.5px] text-[var(--text-primary)] group-hover:text-[var(--accent-indigo)]">
                      {f.name}
                    </span>
                    <span className="numeric ml-auto shrink-0 text-[11px] text-[var(--text-muted)]">
                      {bytes(f.size_bytes)}
                    </span>
                  </button>
                  <div className="flex shrink-0 items-center gap-0.5">
                    <Tooltip content="预览">
                      <button
                        type="button"
                        className="sbox-icon-btn !h-6 !w-6"
                        onClick={() => void openWorkspaceFilePreview(f)}
                        aria-label={`预览 ${f.name}`}
                      >
                        <Eye size={12} />
                      </button>
                    </Tooltip>
                    <Tooltip content="复制路径">
                      <button
                        type="button"
                        className="sbox-icon-btn !h-6 !w-6"
                        onClick={() => copyText(`/workspace/${relPath}`, '文件路径')}
                        aria-label={`复制 ${f.name} 路径`}
                      >
                        <Copy size={12} />
                      </button>
                    </Tooltip>
                    <Tooltip content="完整下载">
                      <a
                        className="sbox-icon-btn !h-6 !w-6"
                        href={downloadUrl}
                        download={f.name}
                        aria-label={`下载 ${f.name}`}
                      >
                        <Download size={12} />
                      </a>
                    </Tooltip>
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </section>

      {/* 文件与产物语法高亮预览弹窗 */}
      <Modal
        open={!!preview}
        onClose={() => setPreview(null)}
        size="lg"
        title={preview?.title}
        description={preview?.subtitle}
        footer={
          preview && (
            <>
              <button
                type="button"
                className={`sbox-btn ${copiedPreview ? '!border-[var(--status-ok)] !text-[var(--badge-ok-text)]' : ''}`}
                onClick={() => copyText(preview.text, '文件内容', true)}
              >
                {copiedPreview ? <Check size={13} /> : <Copy size={13} />}
                <span>{copiedPreview ? '已复制 ✓' : '复制内容'}</span>
              </button>
              <a className="sbox-btn sbox-btn-primary no-underline" href={preview.downloadUrl} download={preview.title}>
                <Download size={13} />
                <span>完整下载</span>
              </a>
            </>
          )
        }
      >
        {preview && previewRender && (
          <div className="code-block !my-0">
            <div className="code-header">
              <div className="flex items-center gap-2">
                <span className="code-lang">{previewRender.language}</span>
                <span className="numeric text-[11px] text-[var(--text-muted)]">
                  {previewRender.lineCount.toLocaleString()} 行
                </span>
              </div>
              <button
                type="button"
                className={`code-copy-btn ${copiedPreview ? 'copied' : ''}`}
                onClick={() => copyText(preview.text, '文件内容', true)}
              >
                {copiedPreview ? '已复制 ✓' : '复制'}
              </button>
            </div>
            <pre className="numeric max-h-[58vh] overflow-auto bg-[var(--code-bg)] p-3.5 text-[12.5px] leading-[1.6] text-[var(--hljs-text)] whitespace-pre">
              {preview.text ? (
                <code className="hljs" dangerouslySetInnerHTML={{ __html: previewRender.safeHtml }} />
              ) : (
                <span className="text-[var(--text-muted)]">（文件为空）</span>
              )}
            </pre>
          </div>
        )}
      </Modal>
    </div>
  )
}
