import {
  BookOpen,
  Cpu,
  Plus,
  RotateCcw,
  Save,
  Sliders,
  Trash2,
  Wifi,
} from 'lucide-react'
import { createContext, useEffect, useMemo, useState } from 'react'
import { errorMessage, json, nUsdToPerMillion, perMillionToNUsd, request, write } from './api'
import { Badge, ConfirmModal, Modal, SelectDropdown, pushToast } from './components/ui'
import type { SelectOption } from './components/ui'
import { thinkingLabel } from './i18n'
import { usePromptTemplates } from './templates'
import type { PromptTemplate } from './templates'

export const thinkingLevels = ['off', 'minimal', 'low', 'medium', 'high', 'xhigh'] as const
const protocols = ['anthropic-messages', 'openai-completions', 'openai-responses'] as const
const prices = ['input_nusd', 'output_nusd', 'cached_nusd', 'cache_write_nusd'] as const
const switches = ['enabled', 'supports_vision', 'supports_thinking', 'is_master_default', 'is_worker_default'] as const

export type Model = {
  id: string
  name: string
  api_type: string
  upstream_model: string
  base_url: string
  context_window: number
  max_output: number
  updated_at: string
  default_thinking: string
  key_hint: string
  has_key: boolean
} & Record<(typeof prices)[number], number> &
  Record<(typeof switches)[number], boolean>

export const Models = createContext<readonly Model[]>([])

export type SettingsTab = 'models' | 'templates' | 'system'

type SystemSettings = {
  max_concurrent_tasks: number
  master_idle_timeout_sec: number
  auto_release_on_report: boolean
}

const PROTOCOL_LABELS: Record<string, string> = {
  'anthropic-messages': 'Anthropic Messages API',
  'openai-completions': 'OpenAI Chat Completions',
  'openai-responses': 'OpenAI Responses API',
}

const SWITCH_LABELS: Record<(typeof switches)[number], string> = {
  enabled: '启用该模型',
  supports_vision: '支持视觉图片',
  supports_thinking: '支持思考推理',
  is_master_default: '默认主控模型',
  is_worker_default: '默认子会话模型',
}

const PRICE_LABELS: Record<(typeof prices)[number], string> = {
  input_nusd: '输入费率 ($ / 百万 Token)',
  output_nusd: '输出费率 ($ / 百万 Token)',
  cached_nusd: '缓存命中 ($ / 百万 Token)',
  cache_write_nusd: '缓存写入 ($ / 百万 Token)',
}

export function SettingsModal({
  open,
  initialTab,
  models,
  refresh,
  onClose,
}: {
  open: boolean
  initialTab: SettingsTab
  models: readonly Model[]
  refresh: () => Promise<void>
  onClose: () => void
}) {
  const [tab, setTab] = useState<SettingsTab>(initialTab)

  useEffect(() => {
    if (open) setTab(initialTab)
  }, [open, initialTab])

  const navItems: { id: SettingsTab; label: string; icon: typeof Cpu }[] = [
    { id: 'models', label: '模型配置', icon: Cpu },
    { id: 'templates', label: '提示词模板', icon: BookOpen },
    { id: 'system', label: '系统设置', icon: Sliders },
  ]

  return (
    <Modal
      open={open}
      onClose={onClose}
      size="xl"
      className="!max-w-[800px]"
      title="设置中心"
      description="管理模型接入与费率、漏洞复现提示词模板及全局调度策略"
    >
      <div className="flex min-h-[480px] flex-col gap-4 sm:flex-row sm:gap-5">
        {/* 左侧导航栏 */}
        <nav className="flex shrink-0 flex-row gap-1 border-b border-[var(--border-subtle)] pb-3 sm:w-44 sm:flex-col sm:border-b-0 sm:border-r sm:pb-0 sm:pr-4">
          {navItems.map((item) => {
            const Icon = item.icon
            const active = tab === item.id
            return (
              <button
                key={item.id}
                type="button"
                onClick={() => setTab(item.id)}
                className={`flex items-center gap-2 rounded-[6px] px-2.5 py-2 text-left text-[12.5px] font-medium transition-colors ${
                  active
                    ? 'bg-[var(--accent-indigo-soft)] text-[var(--badge-indigo-text)]'
                    : 'text-[var(--text-secondary)] hover:bg-[var(--bg-surface-2)] hover:text-[var(--text-primary)]'
                }`}
              >
                <Icon size={14} className="shrink-0" />
                <span className="truncate">{item.label}</span>
              </button>
            )
          })}
        </nav>

        {/* 右侧内容区 */}
        <div className="min-w-0 flex-1">
          {tab === 'models' && <ModelSettingsPanel models={models} refresh={refresh} />}
          {tab === 'templates' && <TemplatesSettingsPanel />}
          {tab === 'system' && <SystemSettingsPanel />}
        </div>
      </div>
    </Modal>
  )
}

function ModelSettingsPanel({
  models,
  refresh,
}: {
  models: readonly Model[]
  refresh: () => Promise<void>
}) {
  const [selectedId, setSelectedId] = useState<string>(models[0]?.id ?? '__new__')
  const profile = useMemo(() => models.find((m) => m.id === selectedId), [models, selectedId])

  const [apiType, setApiType] = useState<string>(profile?.api_type ?? 'openai-completions')
  const [defaultThinking, setDefaultThinking] = useState<string>(profile?.default_thinking ?? 'off')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [confirmDelete, setConfirmDelete] = useState(false)

  useEffect(() => {
    setApiType(profile?.api_type ?? 'openai-completions')
    setDefaultThinking(profile?.default_thinking ?? 'off')
    setError('')
  }, [profile?.id, profile?.api_type, profile?.default_thinking])

  const profileOptions = useMemo<SelectOption<string>[]>(
    () => [
      { value: '__new__', label: '+ 新建模型配置', description: '添加新的上游模型与 API 凭据' },
      ...models.map((m) => ({
        value: m.id,
        label: m.name,
        description: m.upstream_model,
        badges: [
          ...(m.is_master_default ? [{ label: '主控默认', tone: 'indigo' as const }] : []),
          ...(m.is_worker_default ? [{ label: '子会话默认', tone: 'ok' as const }] : []),
          ...(!m.enabled ? [{ label: '已停用', tone: 'muted' as const }] : []),
        ],
      })),
    ],
    [models],
  )

  const protocolOptions = useMemo<SelectOption<string>[]>(
    () => protocols.map((p) => ({ value: p, label: PROTOCOL_LABELS[p] ?? p })),
    [],
  )

  const thinkingOptions = useMemo<SelectOption<string>[]>(
    () => thinkingLevels.map((t) => ({ value: t, label: thinkingLabel(t) })),
    [],
  )

  async function act(fn: () => Promise<string>) {
    setBusy(true)
    setError('')
    try {
      const msg = await fn()
      pushToast(msg, { tone: 'ok' })
    } catch (e) {
      const msg = errorMessage(e)
      setError(msg)
      pushToast(msg, { tone: 'danger' })
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="flex flex-col gap-3.5">
      <div className="flex items-center gap-2">
        <div className="min-w-0 flex-1">
          <SelectDropdown
            value={profile ? profile.id : '__new__'}
            options={profileOptions}
            onChange={(val) => setSelectedId(val)}
            fullWidth
            searchable
            searchPlaceholder="搜索已配置模型…"
            ariaLabel="选择模型配置"
          />
        </div>
        <button
          type="button"
          className="sbox-btn shrink-0"
          onClick={() => setSelectedId('__new__')}
        >
          <Plus size={14} />
          <span>新建</span>
        </button>
      </div>

      <form
        key={profile?.id ?? '__new__'}
        className="flex flex-col gap-3.5"
        onSubmit={(e) => {
          e.preventDefault()
          const form = e.currentTarget
          const fields = new FormData(form)
          const id = String(fields.get('id') ?? '').trim()
          const name = String(fields.get('name') ?? '').trim()
          const baseUrl = String(fields.get('base_url') ?? '').trim()
          const upstreamModel = String(fields.get('upstream_model') ?? '').trim()
          const contextWindow = Number(fields.get('context_window'))
          const maxOutput = Number(fields.get('max_output'))

          if (!id || !name || !upstreamModel) {
            setError('请完整填写配置标识、显示名称与上游模型名')
            return
          }
          if (!/^https?:\/\/.+/i.test(baseUrl)) {
            setError('接口地址需以 http:// 或 https:// 开头')
            return
          }
          if (!Number.isFinite(contextWindow) || contextWindow <= 0 || !Number.isFinite(maxOutput) || maxOutput <= 0) {
            setError('上下文窗口与最大输出 Token 必须为正整数')
            return
          }

          void act(async () => {
            const body: Record<string, unknown> = {
              id,
              name,
              api_type: apiType,
              base_url: baseUrl,
              upstream_model: upstreamModel,
              default_thinking: defaultThinking,
              context_window: contextWindow,
              max_output: maxOutput,
            }
            for (const key of prices) {
              body[key] = perMillionToNUsd(String(fields.get(key) ?? ''))
            }
            for (const key of switches) {
              body[key] = fields.has(key)
            }
            if (!body.supports_thinking) body.default_thinking = 'off'
            if (profile) body.updated_at = profile.updated_at
            const rawKey = String(fields.get('api_key') ?? '').trim()
            if (rawKey) body.api_key = rawKey

            await write(
              profile ? `/models/${encodeURIComponent(profile.id)}` : '/models',
              body,
              profile ? 'PATCH' : 'POST',
            )
            const keyInput = form.elements.namedItem('api_key') as HTMLInputElement | null
            if (keyInput) keyInput.value = ''
            await refresh()
            setSelectedId(String(body.id))
            return '模型配置已保存'
          })
        }}
      >
        {/* 分组 1：基础标识 */}
        <fieldset className="flex flex-col gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-3">
          <legend className="px-1 text-[11px] font-semibold tracking-wide text-[var(--text-muted)]">
            基础信息
          </legend>
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>配置标识（ID）</span>
              <input
                className="sbox-input numeric"
                name="id"
                defaultValue={profile?.id ?? ''}
                readOnly={!!profile}
                placeholder="例如：claude-sonnet-4"
                required
              />
            </label>
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>显示名称</span>
              <input
                className="sbox-input"
                name="name"
                defaultValue={profile?.name ?? ''}
                placeholder="例如：Claude Sonnet 4"
                required
              />
            </label>
          </div>
        </fieldset>

        {/* 分组 2：接口与凭据 */}
        <fieldset className="flex flex-col gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-3">
          <legend className="px-1 text-[11px] font-semibold tracking-wide text-[var(--text-muted)]">
            接口与凭据
          </legend>
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <div className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>协议类型（API）</span>
              <SelectDropdown
                value={apiType}
                options={protocolOptions}
                onChange={setApiType}
                fullWidth
                ariaLabel="协议类型"
              />
            </div>
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>接口地址（Base URL）</span>
              <input
                className="sbox-input numeric"
                name="base_url"
                type="url"
                defaultValue={profile?.base_url ?? ''}
                placeholder="https://api.example.com/v1"
                required
              />
            </label>
          </div>

          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>上游模型名</span>
              <input
                className="sbox-input numeric"
                name="upstream_model"
                defaultValue={profile?.upstream_model ?? ''}
                placeholder="例如：claude-sonnet-4-20250514"
                required
              />
            </label>
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span className="flex items-center justify-between gap-2">
                <span>API 密钥</span>
                {profile && (
                  <Badge size="xs" tone={profile.has_key ? 'ok' : 'warn'}>
                    {profile.has_key ? (profile.key_hint || '已配置') : '未配置'}
                  </Badge>
                )}
              </span>
              <input
                className="sbox-input numeric"
                name="api_key"
                type="password"
                autoComplete="new-password"
                placeholder={profile?.has_key ? '留空则保持当前密钥不变' : '输入服务商 API Key'}
              />
            </label>
          </div>
        </fieldset>

        {/* 分组 3：上下文与能力 */}
        <fieldset className="flex flex-col gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-3">
          <legend className="px-1 text-[11px] font-semibold tracking-wide text-[var(--text-muted)]">
            上下文与能力
          </legend>
          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>上下文窗口</span>
              <input
                className="sbox-input numeric"
                type="number"
                min="1"
                step="1"
                name="context_window"
                defaultValue={profile?.context_window ?? 200000}
                required
              />
            </label>
            <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>最大输出 Token</span>
              <input
                className="sbox-input numeric"
                type="number"
                min="1"
                step="1"
                name="max_output"
                defaultValue={profile?.max_output ?? 8192}
                required
              />
            </label>
            <div className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
              <span>默认思考强度</span>
              <SelectDropdown
                value={defaultThinking}
                options={thinkingOptions}
                onChange={setDefaultThinking}
                fullWidth
                ariaLabel="默认思考强度"
              />
            </div>
          </div>

          <div className="flex flex-wrap gap-x-4 gap-y-2 border-t border-[var(--border-subtle)] pt-2.5 text-[12px]">
            {switches.map((key) => (
              <label key={key} className="inline-flex cursor-pointer items-center gap-1.5 text-[var(--text-primary)]">
                <input
                  type="checkbox"
                  name={key}
                  defaultChecked={profile ? profile[key] : key === 'enabled'}
                  className="accent-[var(--accent-indigo)]"
                />
                <span>{SWITCH_LABELS[key]}</span>
              </label>
            ))}
          </div>
        </fieldset>

        {/* 分组 4：人类可读费率（美元 / 百万 Token） */}
        <details className="rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 px-3 py-2">
          <summary className="cursor-pointer select-none text-[12px] font-medium text-[var(--text-secondary)] hover:text-[var(--text-primary)]">
            费率配置（美元 / 百万 Token，选填）
          </summary>
          <div className="mt-2.5 grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            {prices.map((key) => (
              <label key={key} className="flex flex-col gap-1 text-[11.5px] text-[var(--text-secondary)]">
                <span>{PRICE_LABELS[key]}</span>
                <input
                  className="sbox-input numeric"
                  type="number"
                  min="0"
                  step="0.0001"
                  name={key}
                  defaultValue={profile && profile[key] >= 0 ? nUsdToPerMillion(profile[key]) : ''}
                  placeholder="留空表示不计费"
                />
              </label>
            ))}
          </div>
        </details>

        {error && (
          <div
            className="rounded-[6px] border border-[color-mix(in_srgb,var(--status-danger)_40%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-danger)_10%,transparent)] px-3 py-2 text-[12px] text-[var(--status-danger)]"
            role="alert"
          >
            {error}
          </div>
        )}

        <div className="flex flex-wrap items-center justify-end gap-2 pt-0.5">
          {profile && (
            <>
              <button
                type="button"
                className="sbox-btn sbox-btn-danger mr-auto"
                disabled={busy}
                onClick={() => setConfirmDelete(true)}
              >
                <Trash2 size={13} />
                <span>删除模型</span>
              </button>
              <button
                type="button"
                className="sbox-btn"
                disabled={busy}
                onClick={() =>
                  void act(async () => {
                    const receipt = (await (await write(`/models/${encodeURIComponent(profile.id)}/test`)).json()) as {
                      latency_ms?: number
                    }
                    return `连通性测试通过 · 延迟 ${receipt.latency_ms ?? '—'} ms`
                  })
                }
              >
                <Wifi size={13} />
                <span>测试连通性</span>
              </button>
            </>
          )}
          <button type="submit" className="sbox-btn sbox-btn-primary" disabled={busy}>
            <Save size={13} />
            <span>{busy ? '保存中…' : '保存模型配置'}</span>
          </button>
        </div>
      </form>

      <ConfirmModal
        open={confirmDelete && !!profile}
        danger
        title="删除模型配置"
        description={`确定永久删除模型「${profile?.name ?? ''}」吗？此操作无法撤销。`}
        confirmLabel="确认删除"
        onCancel={() => setConfirmDelete(false)}
        onConfirm={async () => {
          if (!profile) return
          await act(async () => {
            await request(`/models/${encodeURIComponent(profile.id)}`, { method: 'DELETE' })
            await refresh()
            setSelectedId('__new__')
            return `已删除模型「${profile.name}」`
          })
          setConfirmDelete(false)
        }}
      />
    </div>
  )
}

function TemplatesSettingsPanel() {
  const templates = usePromptTemplates((s) => s.templates)
  const upsert = usePromptTemplates((s) => s.upsert)
  const remove = usePromptTemplates((s) => s.remove)
  const resetBuiltins = usePromptTemplates((s) => s.resetBuiltins)

  const [editingId, setEditingId] = useState<string | null>(null)
  const [name, setName] = useState('')
  const [category, setCategory] = useState('漏洞复现')
  const [text, setText] = useState('')
  const [deleteTarget, setDeleteTarget] = useState<PromptTemplate | null>(null)

  const startEdit = (tpl: PromptTemplate) => {
    setEditingId(tpl.id)
    setName(tpl.name)
    setCategory(tpl.category)
    setText(tpl.text)
  }

  const clearForm = () => {
    setEditingId(null)
    setName('')
    setCategory('漏洞复现')
    setText('')
  }

  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-center justify-between gap-2">
        <span className="text-[12px] text-[var(--text-secondary)]">
          已保存 <span className="numeric font-medium text-[var(--text-primary)]">{templates.length}</span> 个模板（可在底部「+」菜单一键插入）
        </span>
        <button
          type="button"
          className="sbox-btn !h-7 !text-[11.5px]"
          onClick={() => {
            resetBuiltins()
            clearForm()
            pushToast('已恢复内置漏洞复现模板', { tone: 'ok' })
          }}
        >
          <RotateCcw size={12} />
          <span>恢复内置模板</span>
        </button>
      </div>

      <div className="max-h-48 space-y-1.5 overflow-y-auto pr-1">
        {templates.map((tpl) => {
          const isEditing = editingId === tpl.id
          return (
            <div
              key={tpl.id}
              className={`flex items-start justify-between gap-2 rounded-[8px] border px-3 py-2 transition-colors ${
                isEditing
                  ? 'border-[var(--accent-indigo)] bg-[var(--accent-indigo-soft)]'
                  : 'border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 hover:border-[var(--border-default)]'
              }`}
            >
              <button type="button" onClick={() => startEdit(tpl)} className="min-w-0 flex-1 text-left">
                <div className="flex items-center gap-2">
                  <span className="truncate text-[12.5px] font-medium text-[var(--text-primary)]">{tpl.name}</span>
                  <Badge size="xs" tone="muted">
                    {tpl.category}
                  </Badge>
                </div>
                <p className="mt-0.5 line-clamp-2 text-[11.5px] text-[var(--text-secondary)]">{tpl.text}</p>
              </button>
              <button
                type="button"
                className="sbox-icon-btn !h-6.5 !w-6.5 text-[var(--text-muted)] hover:!text-[var(--status-danger)]"
                aria-label={`删除模板 ${tpl.name}`}
                onClick={() => setDeleteTarget(tpl)}
              >
                <Trash2 size={13} />
              </button>
            </div>
          )
        })}
      </div>

      <form
        className="flex flex-col gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-3"
        onSubmit={(e) => {
          e.preventDefault()
          if (!name.trim() || !text.trim()) return
          upsert({ id: editingId ?? undefined, name, category, text })
          pushToast(editingId ? '模板已更新' : '模板已添加', { tone: 'ok' })
          clearForm()
        }}
      >
        <div className="text-[12px] font-semibold text-[var(--text-primary)]">
          {editingId ? '编辑模板' : '新增提示词模板'}
        </div>
        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
          <input
            className="sbox-input"
            placeholder="模板名称（如：内核提权复现）"
            value={name}
            onChange={(e) => setName(e.target.value)}
            maxLength={48}
            required
          />
          <input
            className="sbox-input"
            placeholder="分类标签（如：内核安全）"
            value={category}
            onChange={(e) => setCategory(e.target.value)}
            maxLength={24}
          />
        </div>
        <textarea
          className="sbox-textarea"
          rows={3}
          placeholder="输入提示词正文内容…"
          value={text}
          onChange={(e) => setText(e.target.value)}
          maxLength={4000}
          required
        />
        <div className="flex items-center justify-end gap-2">
          {editingId && (
            <button type="button" className="sbox-btn" onClick={clearForm}>
              取消编辑
            </button>
          )}
          <button type="submit" className="sbox-btn sbox-btn-primary">
            <Save size={13} />
            <span>{editingId ? '保存修改' : '添加模板'}</span>
          </button>
        </div>
      </form>

      <ConfirmModal
        open={!!deleteTarget}
        danger
        title="删除提示词模板"
        description={`确定删除模板「${deleteTarget?.name ?? ''}」吗？`}
        confirmLabel="确认删除"
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => {
          if (deleteTarget) {
            remove(deleteTarget.id)
            if (editingId === deleteTarget.id) clearForm()
            pushToast(`已删除模板「${deleteTarget.name}」`, { tone: 'ok' })
          }
          setDeleteTarget(null)
        }}
      />
    </div>
  )
}

function SystemSettingsPanel() {
  const [settings, setSettings] = useState<SystemSettings | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  useEffect(() => {
    const ac = new AbortController()
    void json<SystemSettings>('/settings', { signal: ac.signal }).then(setSettings, (e) => {
      if (!ac.signal.aborted) setError(errorMessage(e))
    })
    return () => ac.abort()
  }, [])

  if (!settings) {
    return (
      <div className="py-10 text-center text-[12.5px] text-[var(--text-muted)]">
        {error ? <span className="text-[var(--status-danger)]">{error}</span> : '正在读取系统设置…'}
      </div>
    )
  }

  return (
    <form
      className="flex flex-col gap-3.5"
      onSubmit={async (e) => {
        e.preventDefault()
        const form = new FormData(e.currentTarget)
        setBusy(true)
        setError('')
        try {
          const updated = (await (
            await write(
              '/settings',
              {
                max_concurrent_tasks: Number(form.get('max_concurrent_tasks')),
                master_idle_timeout_sec: Number(form.get('master_idle_timeout_sec')),
                auto_release_on_report: form.has('auto_release_on_report'),
              },
              'PATCH',
            )
          ).json()) as SystemSettings
          setSettings(updated)
          pushToast('系统设置已保存', { tone: 'ok' })
        } catch (err) {
          const msg = errorMessage(err)
          setError(msg)
          pushToast(msg, { tone: 'danger' })
        } finally {
          setBusy(false)
        }
      }}
    >
      <div className="grid grid-cols-1 gap-3 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-3 sm:grid-cols-2">
        <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
          <span>最大并发任务数</span>
          <input
            className="sbox-input numeric"
            name="max_concurrent_tasks"
            type="number"
            min="1"
            max="256"
            defaultValue={settings.max_concurrent_tasks}
            required
          />
          <span className="text-[11px] text-[var(--text-muted)]">同时运行的子会话沙箱数量上限</span>
        </label>

        <label className="flex flex-col gap-1 text-[12px] text-[var(--text-secondary)]">
          <span>主会话空闲休眠时间（秒）</span>
          <input
            className="sbox-input numeric"
            name="master_idle_timeout_sec"
            type="number"
            min="0"
            max="86400"
            defaultValue={settings.master_idle_timeout_sec}
            required
          />
          <span className="text-[11px] text-[var(--text-muted)]">填写 0 表示总控主会话常驻不休眠</span>
        </label>
      </div>

      <label className="flex cursor-pointer items-start gap-2.5 rounded-[8px] border border-[var(--border-subtle)] bg-[var(--bg-surface-1)]/60 p-3 hover:border-[var(--border-default)]">
        <input
          type="checkbox"
          name="auto_release_on_report"
          defaultChecked={settings.auto_release_on_report}
          className="mt-0.5 accent-[var(--accent-indigo)]"
        />
        <div>
          <div className="text-[12.5px] font-medium text-[var(--text-primary)]">结项汇报后自动释放算力</div>
          <div className="mt-0.5 text-[11.5px] text-[var(--text-secondary)]">
            子会话提交结项汇报后自动释放其沙箱计算资源，保留工作区与交付产物。
          </div>
        </div>
      </label>

      {error && (
        <div
          className="rounded-[6px] border border-[color-mix(in_srgb,var(--status-danger)_40%,var(--border-default))] bg-[color-mix(in_srgb,var(--status-danger)_10%,transparent)] px-3 py-2 text-[12px] text-[var(--status-danger)]"
          role="alert"
        >
          {error}
        </div>
      )}

      <div className="flex justify-end">
        <button type="submit" className="sbox-btn sbox-btn-primary" disabled={busy}>
          <Save size={13} />
          <span>{busy ? '保存中…' : '保存系统设置'}</span>
        </button>
      </div>
    </form>
  )
}
