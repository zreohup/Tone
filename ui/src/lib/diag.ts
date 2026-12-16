import type { DiagLogEntry } from './types'

const MAX_RING = 40
const DEBOUNCE_MS = 10_000
const RATE_WINDOW_MS = 60_000
const MAX_PER_MIN = 5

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

interface DiagBridge {
  ReportDiag?: (
    component: string,
    errorCode: string,
    severity: 'info' | 'warn' | 'critical',
    summary: string,
    detail: string,
  ) => Promise<unknown>
}

const ring: DiagLogEntry[] = []
const lastFpAt = new Map<string, number>()
const sentTimes: number[] = []
let diagCtx = { authenticated: false, fpPrefix: '', bearerToken: '' }
let inFlightReport = false

export function setDiagContext(next: { authenticated?: boolean; fpPrefix?: string; bearerToken?: string }): void {
  if (next.authenticated !== undefined) diagCtx.authenticated = next.authenticated
  if (next.fpPrefix !== undefined) diagCtx.fpPrefix = next.fpPrefix
  if (next.bearerToken !== undefined) diagCtx.bearerToken = next.bearerToken
}

const SKEY = '[a-z0-9_.-]*(?:key|token|secret|password|pwd|authorization)[a-z0-9_.-]*'
const RE_ESC_JSON = new RegExp(`\\\\"(${SKEY})\\\\"\\s*:\\s*\\\\"(?:\\\\\\\\.|[^"\\\\])*\\\\"`, 'gi')
const RE_JSON = new RegExp(`"(${SKEY})"\\s*:\\s*"(?:\\\\.|[^"\\\\])*"`, 'gi')
const RE_INLINE_Q = new RegExp(`(^|[\\s,&;?(])(${SKEY})\\s*([=:])\\s*(["'])(?:\\\\.|(?!\\4)[^\\\\])*\\4`, 'gi')
const RE_INLINE_U = new RegExp(`(^|[\\s,&;?(])(${SKEY})\\s*([=:])\\s*(?!Bearer\\b)(?!["'])([^\\s,;}"'&]+)`, 'gi')

export function scrubDiagText(input: string): string {
  if (!input) return ''
  return input
    .replace(/\bBearer\s+[A-Za-z0-9._~+/-]+=*/gi, 'Bearer [REDACTED]')
    .replace(/\bdsb_live_[A-Za-z0-9_-]+/g, '[REDACTED]')
    .replace(/\bsk-[A-Za-z0-9._-]{3,}/g, '[REDACTED]')
    .replace(/\b(?:vst|vct|vrt)_[A-Za-z0-9._~+/-]+=*/g, '[REDACTED]')
    .replace(RE_ESC_JSON, '\\"$1\\":\\"[REDACTED]\\"')
    .replace(RE_JSON, '"$1":"[REDACTED]"')
    .replace(RE_INLINE_Q, '$1$2$3$4[REDACTED]$4')
    .replace(RE_INLINE_U, '$1$2$3[REDACTED]')
    .replace(/(?<!\d)(1[3-9]\d)\d{4}(\d{4})(?!\d)/g, '$1****$2')
    .replace(/(\+\d{1,3}[-\s]?\(?\d{2,4}\)?)[-\s]?(?:\d[-\s]?){2,6}(\d{4})(?!\d)/g, '$1****$2')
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
      attrs[k] = scrubDiagText(String(v)).slice(0, 256)
    }
  }
  const entry: DiagLogEntry = {
    time_utc: new Date().toISOString(),
    level: input.level ?? 'error',
    source: input.component ? `${input.component}:${input.errorCode ?? 'err'}` : input.errorCode,
    message: scrubDiagText(input.message).slice(0, 512),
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
  lastFpAt.clear()
  sentTimes.length = 0
  diagCtx = { authenticated: false, fpPrefix: '', bearerToken: '' }
  inFlightReport = false
}

function isDiagLoop(input: DiagReportInput): boolean {
  if (input.component === 'diag' || input.errorCode.includes('diag_report')) return true
  const hay = `${input.summary}\n${input.detail ?? ''}`
  return hay.includes('/api/v1/diag/report')
}

function allowReport(fp: string, nowMs: number): boolean {
  const prev = lastFpAt.get(fp)
  if (prev !== undefined && nowMs - prev < DEBOUNCE_MS) {
    return false
  }
  while (sentTimes.length > 0 && nowMs - sentTimes[0] >= RATE_WINDOW_MS) {
    sentTimes.shift()
  }
  if (sentTimes.length >= MAX_PER_MIN) {
    return false
  }
  if (lastFpAt.size > 100) {
    for (const [k, ts] of lastFpAt) {
      if (nowMs - ts >= RATE_WINDOW_MS) lastFpAt.delete(k)
    }
  }
  lastFpAt.set(fp, nowMs)
  sentTimes.push(nowMs)
  return true
}

function getDiagBridge(): DiagBridge | null {
  if (typeof window === 'undefined') return null
  const g = window as unknown as {
    go?: { main?: { Bridge?: DiagBridge }; voxapp?: { Bridge?: DiagBridge } }
  }
  return g.go?.main?.Bridge ?? g.go?.voxapp?.Bridge ?? null
}

export async function reportDiag(input: DiagReportInput, nowMs = Date.now()): Promise<boolean> {
  if (inFlightReport || isDiagLoop(input)) return false
  const fp = `${input.component}|${input.errorCode}`
  if (!allowReport(fp, nowMs)) return false

  const severity = input.severity ?? 'warn'
  const summary = scrubDiagText(input.summary).slice(0, 512)
  const detail = scrubDiagText(input.detail ?? '').slice(0, 2048)
  const logs = (input.logs ?? getDiagRingSnapshot(20)).map((l) => ({
    ...l,
    message: scrubDiagText(l.message).slice(0, 512),
  }))

  inFlightReport = true
  try {
    const bridge = getDiagBridge()
    if (bridge?.ReportDiag) {
      await bridge.ReportDiag(input.component, input.errorCode, severity, summary, detail)
      return true
    }
    if (typeof fetch !== 'function') return false
    const headers: Record<string, string> = { 'content-type': 'application/json' }
    if (diagCtx.bearerToken) {
      headers.Authorization = `Bearer ${diagCtx.bearerToken}`
    }
    await fetch('/api/v1/diag/report', {
      method: 'POST',
      credentials: 'same-origin',
      headers,
      body: JSON.stringify({
        component: input.component,
        error_code: input.errorCode,
        severity,
        summary,
        detail,
        logs,
        fp_prefix: input.fpPrefix ?? diagCtx.fpPrefix,
        preauth: input.preauth ?? !diagCtx.authenticated,
      }),
    })
    return true
  } catch {
    return false
  } finally {
    inFlightReport = false
  }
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
