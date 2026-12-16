import type { DiagLogEntry } from './types'

const MAX_RING = 40

export interface DiagReportInput {
  component: string
  errorCode: string
  severity?: 'info' | 'warn' | 'critical'
  summary: string
  detail?: string
  logs?: DiagLogEntry[]
  fpPrefix?: string
  preauth?: boolean
}

export interface DiagContextState {
  authenticated: boolean
  fpPrefix: string
  bearerToken: string
}

const ring: DiagLogEntry[] = []
let diagCtx: DiagContextState = { authenticated: false, fpPrefix: '', bearerToken: '' }
let resetSender: (() => void) | null = null

export function setDiagContext(next: Partial<DiagContextState>): void {
  if (next.authenticated !== undefined) diagCtx.authenticated = next.authenticated
  if (next.fpPrefix !== undefined) diagCtx.fpPrefix = next.fpPrefix
  if (next.bearerToken !== undefined) diagCtx.bearerToken = next.bearerToken
}

export function recordDiagEvent(input: {
  level?: 'info' | 'warn' | 'error'
  component?: string
  errorCode?: string
  message: string
  attrs?: Record<string, string>
}): DiagLogEntry {
  const attrs: Record<string, string> = {}
  if (input.attrs) {
    for (const [k, v] of Object.entries(input.attrs).slice(0, 8)) {
      attrs[k] = String(v).slice(0, 256)
    }
  }
  const entry: DiagLogEntry = {
    time_utc: new Date().toISOString(),
    level: input.level ?? 'error',
    source: input.component ? `${input.component}:${input.errorCode ?? 'err'}` : input.errorCode,
    message: String(input.message ?? '').slice(0, 512),
    attrs: Object.keys(attrs).length > 0 ? attrs : undefined,
  }
  if (ring.length >= MAX_RING) {
    ring.shift()
  }
  ring.push(entry)
  return entry
}

export function getDiagRingSnapshot(limit = MAX_RING): DiagLogEntry[] {
  const n = Math.max(0, Math.min(limit, ring.length))
  return n === 0 ? [] : ring.slice(ring.length - n).map((e) => ({ ...e }))
}

export function clearDiagState(): void {
  ring.length = 0
  diagCtx = { authenticated: false, fpPrefix: '', bearerToken: '' }
  resetSender?.()
}

export async function reportDiag(input: DiagReportInput, nowMs = Date.now()): Promise<boolean> {
  if (
    input.component === 'diag' ||
    input.errorCode.includes('diag_report') ||
    input.summary.includes('/api/v1/diag/report') ||
    (input.detail ?? '').includes('/api/v1/diag/report')
  ) {
    return false
  }
  const mod = await import('./diag-send')
  resetSender = mod.resetDiagSendState
  return mod.sendDiagReport(input, { ...diagCtx }, getDiagRingSnapshot(20), nowMs)
}

export function installGlobalDiagHooks(): () => void {
  if (typeof window === 'undefined' || typeof window.addEventListener !== 'function') {
    return () => {}
  }
  const onError = (ev: ErrorEvent) => {
    const msg = ev.error instanceof Error ? ev.error.message : ev.message || 'Unhandled script error'
    const src = ev.filename ? `${ev.filename}:${ev.lineno}:${ev.colno}` : 'window'
    recordDiagEvent({ level: 'error', component: 'ui', errorCode: 'window_error', message: `${msg} (${src})` })
    void reportDiag({
      component: 'ui',
      errorCode: 'window_error',
      severity: 'warn',
      summary: msg,
      detail: src,
    })
  }
  const onRejection = (ev: PromiseRejectionEvent) => {
    const reason = ev.reason instanceof Error ? ev.reason.message : String(ev.reason ?? 'Unhandled promise rejection')
    if (reason.includes('/api/v1/diag/report')) return
    recordDiagEvent({ level: 'error', component: 'ui', errorCode: 'unhandled_rejection', message: reason })
    void reportDiag({
      component: 'ui',
      errorCode: 'unhandled_rejection',
      severity: 'warn',
      summary: reason,
      detail: ev.reason instanceof Error ? (ev.reason.stack ?? '').slice(0, 1024) : '',
    })
  }
  window.addEventListener('error', onError)
  window.addEventListener('unhandledrejection', onRejection)
  return () => {
    window.removeEventListener('error', onError)
    window.removeEventListener('unhandledrejection', onRejection)
  }
}
