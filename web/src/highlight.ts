import highlight from 'highlight.js/lib/core'
import bash from 'highlight.js/lib/languages/bash'
import c from 'highlight.js/lib/languages/c'
import cpp from 'highlight.js/lib/languages/cpp'
import css from 'highlight.js/lib/languages/css'
import diff from 'highlight.js/lib/languages/diff'
import go from 'highlight.js/lib/languages/go'
import ini from 'highlight.js/lib/languages/ini'
import jsonLanguage from 'highlight.js/lib/languages/json'
import markdownLang from 'highlight.js/lib/languages/markdown'
import python from 'highlight.js/lib/languages/python'
import rust from 'highlight.js/lib/languages/rust'
import sql from 'highlight.js/lib/languages/sql'
import typescript from 'highlight.js/lib/languages/typescript'
import xml from 'highlight.js/lib/languages/xml'
import yaml from 'highlight.js/lib/languages/yaml'

const REGISTERED: Record<string, Parameters<typeof highlight.registerLanguage>[1]> = {
  bash,
  c,
  cpp,
  css,
  diff,
  go,
  ini,
  json: jsonLanguage,
  markdown: markdownLang,
  python,
  rust,
  sql,
  typescript,
  xml,
  yaml,
}

for (const [name, grammar] of Object.entries(REGISTERED)) {
  highlight.registerLanguage(name, grammar)
}

highlight.registerAliases(['sh', 'shell', 'zsh'], { languageName: 'bash' })
highlight.registerAliases(['ts', 'tsx', 'javascript', 'js', 'jsx', 'mjs', 'cjs'], { languageName: 'typescript' })
highlight.registerAliases(['c++', 'cc', 'cxx', 'hpp', 'hh'], { languageName: 'cpp' })
highlight.registerAliases(['h'], { languageName: 'c' })
highlight.registerAliases(['py'], { languageName: 'python' })
highlight.registerAliases(['rs'], { languageName: 'rust' })
highlight.registerAliases(['yml'], { languageName: 'yaml' })
highlight.registerAliases(['html', 'htm', 'svg'], { languageName: 'xml' })
highlight.registerAliases(['md'], { languageName: 'markdown' })
highlight.registerAliases(['toml', 'cfg', 'conf'], { languageName: 'ini' })
highlight.registerAliases(['patch'], { languageName: 'diff' })

export function escapeHtml(text: string): string {
  return text
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
}

const EXT_TO_LANG: Readonly<Record<string, string>> = {
  sh: 'bash',
  bash: 'bash',
  zsh: 'bash',
  c: 'c',
  h: 'c',
  cc: 'cpp',
  cpp: 'cpp',
  cxx: 'cpp',
  hpp: 'cpp',
  css: 'css',
  diff: 'diff',
  patch: 'diff',
  go: 'go',
  html: 'xml',
  htm: 'xml',
  xml: 'xml',
  svg: 'xml',
  ini: 'ini',
  toml: 'ini',
  conf: 'ini',
  cfg: 'ini',
  json: 'json',
  js: 'typescript',
  jsx: 'typescript',
  mjs: 'typescript',
  ts: 'typescript',
  tsx: 'typescript',
  md: 'markdown',
  py: 'python',
  rs: 'rust',
  sql: 'sql',
  yaml: 'yaml',
  yml: 'yaml',
}

export function detectLanguageFromFilename(filename: string): string | undefined {
  const base = filename.split('/').pop()?.toLowerCase() ?? ''
  if (base === 'makefile' || base === 'dockerfile') return 'bash'
  const dot = base.lastIndexOf('.')
  if (dot < 0) return undefined
  return EXT_TO_LANG[base.slice(dot + 1)]
}

export function highlightCode(text: string, lang?: string, maxLength = 48_000): { html: string; language?: string } {
  const normalized = lang?.trim().toLowerCase()
  if (normalized && highlight.getLanguage(normalized) && text.length <= maxLength) {
    try {
      return {
        html: highlight.highlight(text, { language: normalized, ignoreIllegals: true }).value,
        language: normalized,
      }
    } catch {
      // 回退纯文本转义
    }
  }
  return { html: escapeHtml(text), language: normalized || undefined }
}
