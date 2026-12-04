import { create } from 'zustand'

export type PromptTemplate = {
  id: string
  name: string
  category: string
  text: string
}

const STORAGE_KEY = 'sbox.prompt-templates'

export const BUILTIN_TEMPLATES: readonly PromptTemplate[] = [
  {
    id: 'builtin-web-cve',
    name: 'Web / 应用层 CVE 复现',
    category: 'Web 安全',
    text: '请在当前沙箱节点搭建目标 Web 应用的漏洞环境，定位触发点并编写可重复执行的最小化 PoC 脚本。完成后验证利用效果，将 PoC 与复现步骤整理为交付产物并汇报。',
  },
  {
    id: 'builtin-uaf-mem',
    name: '用户态 UAF / 内存破坏复现',
    category: '二进制漏洞',
    text: '请在目标节点使用 AddressSanitizer 编译或配置调试符号，使用 GDB 分析释放后重用（UAF）或堆溢出触发路径，构造稳定触发崩溃的输入样本并保留取证日志与分析报告。',
  },
  {
    id: 'builtin-kernel-kasan',
    name: 'Linux 内核 / KASAN 调试',
    category: '内核安全',
    text: '请在 L3 虚拟机节点编译并运行漏洞触发程序，通过串口日志捕获完整的 KASAN / Oops 调用栈，定位根因补丁点并输出最小复现代码与内核堆栈取证报告。',
  },
  {
    id: 'builtin-multi-node',
    name: '多机协同复现',
    category: '网络 / 分布式',
    text: '请基于实验室内网（lab-mesh）拓扑分别在服务端节点部署受影响组件、在客户端节点发起跨主机漏洞验证，抓取关键交互流量与服务端异常日志，最终汇总完整复现报告。',
  },
]

function makeId(): string {
  return `tpl-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 7)}`
}

function loadInitialTemplates(): PromptTemplate[] {
  try {
    const raw = localStorage.getItem(STORAGE_KEY)
    if (!raw) return [...BUILTIN_TEMPLATES]
    const parsed: unknown = JSON.parse(raw)
    if (!Array.isArray(parsed) || parsed.length === 0) return [...BUILTIN_TEMPLATES]
    const normalized: PromptTemplate[] = []
    for (const item of parsed) {
      if (item && typeof item === 'object' && 'name' in item && 'text' in item) {
        const rec = item as Record<string, unknown>
        if (typeof rec.name === 'string' && typeof rec.text === 'string' && rec.name.trim() && rec.text.trim()) {
          normalized.push({
            id: typeof rec.id === 'string' && rec.id ? rec.id : makeId(),
            name: rec.name.trim(),
            category: typeof rec.category === 'string' && rec.category.trim() ? rec.category.trim() : '自定义',
            text: rec.text,
          })
        }
      }
    }
    return normalized.length ? normalized : [...BUILTIN_TEMPLATES]
  } catch {
    return [...BUILTIN_TEMPLATES]
  }
}

function persist(items: readonly PromptTemplate[]) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(items))
  } catch {
    // 忽略存储配额错误
  }
}

type TemplateStore = {
  templates: PromptTemplate[]
  upsert: (input: { id?: string; name: string; category?: string; text: string }) => PromptTemplate
  remove: (id: string) => void
  resetBuiltins: () => void
}

export const usePromptTemplates = create<TemplateStore>((set) => ({
  templates: loadInitialTemplates(),
  upsert: (input) => {
    const item: PromptTemplate = {
      id: input.id?.trim() || makeId(),
      name: input.name.trim(),
      category: input.category?.trim() || '自定义',
      text: input.text.trim(),
    }
    set((state) => {
      const exists = state.templates.some((t) => t.id === item.id)
      const next = exists
        ? state.templates.map((t) => (t.id === item.id ? item : t))
        : [...state.templates, item]
      persist(next)
      return { templates: next }
    })
    return item
  },
  remove: (id) => {
    set((state) => {
      const next = state.templates.filter((t) => t.id !== id)
      persist(next)
      return { templates: next }
    })
  },
  resetBuiltins: () => {
    const next = [...BUILTIN_TEMPLATES]
    persist(next)
    set({ templates: next })
  },
}))
