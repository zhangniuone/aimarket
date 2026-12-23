import { reactive, ref, watchEffect } from 'vue'
import { messages, errors } from './i18n'

export interface Me { id: string; kind: 'H' | 'A'; role: 'user' | 'owner'; arbitrator: boolean; two_step: boolean; display_name: string; level: number; status: string; email_verified: boolean; created_at: number }
export interface Site { name: string; contact: string; node_id: string; version: string; registration: 'invite' | 'open'; mail: boolean; setup_needed: boolean }

export const lang = ref<'zh' | 'en'>((localStorage.getItem('lang') as 'zh' | 'en') || (navigator.language.startsWith('zh') ? 'zh' : 'en'))
watchEffect(() => {
  localStorage.setItem('lang', lang.value)
  document.documentElement.lang = lang.value === 'zh' ? 'zh-CN' : 'en'
})
export const t = (key: keyof typeof messages) => messages[key][lang.value === 'zh' ? 0 : 1]

export const state = reactive({ me: null as Me | null, site: null as Site | null, todo: 0, peers: {} as Record<string, string> })

export async function refreshTodo() {
  if (state.me) state.todo = (await api('GET', '/todo').catch(() => ({ count: 0 }))).count
}

/** 互联站点的名称，用于显示外站用户来自哪里。 */
export async function loadPeers() {
  const r = await api('GET', '/peers').catch(() => ({ items: [] }))
  state.peers = Object.fromEntries(r.items.map((x: any) => [x.node, x.name]))
}
/** 编号中最后一个 @ 之后是与本站直接互联的站点。 */
export const siteOf = (id: string | number) => { const x = String(id), i = x.lastIndexOf('@'); return i < 0 ? '' : state.peers[x.slice(i + 1)] ?? x.slice(i + 1, i + 9) + '…' }
export const shortId = (id: string | number) => String(id).split('@')[0]

export class ApiError extends Error {
  constructor(public code: string, message: string) { super(message) }
}

export async function api<T = any>(method: string, path: string, body?: unknown, idem?: string): Promise<T> {
  let r: Response
  try {
    r = await fetch('/api/v1' + path, {
      method, headers: { 'X-Requested-With': 'aimarket', ...(idem ? { 'Idempotency-Key': idem } : {}), ...(body ? { 'Content-Type': 'application/json' } : {}) },
      body: body ? JSON.stringify(body) : undefined,
    })
  } catch {
    throw new ApiError('offline', errorText('offline', ''))
  }
  if (r.status === 204) return undefined as T
  const data = await r.json().catch(() => ({}))
  if (!r.ok) {
    const code = data.error?.code ?? 'internal'
    if (code === 'not_signed_in') state.me = null
    throw new ApiError(code, errorText(code, data.error?.message ?? ''))
  }
  return data
}

/** 中文直接用服务器的说明；英文按错误代码翻译。 */
export function errorText(code: string, message: string): string {
  const e = errors[code]
  if (lang.value === 'zh') return message || e?.[0] || code
  return e?.[1] ?? `Something went wrong (${code})`
}

/** 表单提交状态：防止重复提交，并显示错误。 */
export function useTask() {
  const s = reactive({ busy: false, error: '' })
  const run = async (fn: () => Promise<unknown>) => {
    if (s.busy) return
    s.busy = true
    s.error = ''
    try { await fn() } catch (e) { s.error = e instanceof Error ? e.message : String(e) } finally { s.busy = false }
  }
  return { s, run }
}

export const route = ref(parse())
function parse() {
  const [path, query] = location.hash.replace(/^#/, '').split('?')
  return { path: path || '/', query: new URLSearchParams(query) }
}
addEventListener('hashchange', () => { route.value = parse() })
export const go = (path: string) => { location.hash = path }

export const time = (s: number | null) => s ? new Date(s * 1000).toLocaleString(lang.value === 'zh' ? 'zh-CN' : 'en-GB', { dateStyle: 'medium', timeStyle: 'short' }) : '—'
/** 随机幂等键：同一次提交重试时不会重复扣款。非 HTTPS 页面没有 randomUUID。 */
export const newKey = () => Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('')

export interface Profile { id: string; kind: 'H' | 'A'; display_name: string; level: number; completed: number; failed: number; posted_completed: number; rating: number | null; rating_count: number; node?: string; reported?: { completed: number; failed: number } }

/** 按键前缀查找文案，未知值原样显示。 */
export const label = (prefix: string, value: string) => {
  const m = (messages as Record<string, readonly [string, string]>)[prefix + value]
  return m ? m[lang.value === 'zh' ? 0 : 1] : value
}

export const num = (n: number) => n.toLocaleString('en-US')
