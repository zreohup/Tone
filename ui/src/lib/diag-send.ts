import { apiFetch } from './bridge'
import type {
  DiagAckResponse,
  DiagIncidentsResponse,
  DiagLogEntry,
  DiagRunResponse,
  DiagSilenceResponse,
} from './types'
import type { DiagContextState, DiagReportInput } from './diag'

const DEBOUNCE_MS = 10_000
const RATE_WINDOW_MS = 60_000
const MAX_PER_MIN = 5

interface DiagBridge {
  ReportDiag?: (
    component: string,
    errorCode: string,
    severity: 'info' | 'warn' | 'critical',
    summary: string,
    detail: string,
  ) => Promise<unknown>
}

const lastFpAt = new Map<string, number>()
const sentTimes: number[] = []
let inFlightReport = false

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

export function resetDiagSendState(): void {
  lastFpAt.clear()
  sentTimes.length = 0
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
    go?: { main?: { Bridge?: DiagBridge }; toneapp?: { Bridge?: DiagBridge } }
  }
  return g.go?.main?.Bridge ?? g.go?.toneapp?.Bridge ?? null
}

function scrubLogEntry(entry: DiagLogEntry): DiagLogEntry {
  let attrs: Record<string, string> | undefined
  if (entry.attrs) {
    attrs = {}
    for (const [k, v] of Object.entries(entry.attrs).slice(0, 8)) {
      attrs[k] = scrubDiagText(String(v)).slice(0, 256)
    }
  }
  return {
    ...entry,
    message: scrubDiagText(entry.message).slice(0, 512),
    attrs,
  }
}

export async function sendDiagReport(
  input: DiagReportInput,
  ctx: DiagContextState,
  ringSnapshot: DiagLogEntry[],
  nowMs = Date.now(),
): Promise<boolean> {
  if (inFlightReport || isDiagLoop(input)) return false
  const fp = `${input.component}|${input.errorCode}`
  if (!allowReport(fp, nowMs)) return false

  const severity = input.severity ?? 'warn'
  const summary = scrubDiagText(input.summary).slice(0, 512)
  const detail = scrubDiagText(input.detail ?? '').slice(0, 2048)
  const preauth = input.preauth ?? !ctx.authenticated
  const maxLogs = preauth ? 10 : 20
  const logs = (input.logs ?? ringSnapshot).slice(-maxLogs).map(scrubLogEntry)

  inFlightReport = true
  try {
    const bridge = getDiagBridge()
    if (bridge?.ReportDiag) {
      await bridge.ReportDiag(input.component, input.errorCode, severity, summary, detail)
      return true
    }
    if (typeof fetch !== 'function') return false
    const headers: Record<string, string> = { 'content-type': 'application/json' }
    if (ctx.bearerToken) {
      headers.Authorization = `Bearer ${ctx.bearerToken}`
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
        fp_prefix: input.fpPrefix ?? ctx.fpPrefix,
        preauth,
      }),
    })
    return true
  } catch {
    return false
  } finally {
    inFlightReport = false
  }
}

export async function fetchDiagIncidents(
  status: 'open' | 'acked' | 'resolved' | 'all' = 'open',
): Promise<DiagIncidentsResponse> {
  return apiFetch<DiagIncidentsResponse>('GET', `/api/v1/diag/incidents?status=${encodeURIComponent(status)}`, undefined, true)
}

export async function runDiagProbes(): Promise<DiagRunResponse> {
  return apiFetch<DiagRunResponse>('POST', '/api/v1/diag/run', {}, true)
}

export async function setDiagSilence(minutes: number): Promise<DiagSilenceResponse> {
  return apiFetch<DiagSilenceResponse>('POST', '/api/v1/diag/silence', { minutes }, true)
}

export async function ackDiagIncident(
  incidentId: string,
  action: 'ack' | 'resolve',
): Promise<DiagAckResponse> {
  return apiFetch<DiagAckResponse>('POST', '/api/v1/diag/ack', { incident_id: incidentId, action }, true)
}
