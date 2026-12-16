import { recordDiagEvent, reportDiag } from './diag'
import type { GuardAlertEvent, UtteranceItem, VoiceCallState } from './types'

export interface DiagWsEvent {
  incident_id?: string
  fingerprint?: string
  component?: string
  error_code?: string
  severity?: 'info' | 'warn' | 'critical'
  status?: 'open' | 'resolved'
  summary?: string
  client_ip?: string
  device_id?: string
  fp_prefix?: string
  occurrences?: number
  diag_group_id?: string
  server_ts?: number
}

export type WsMessage =
  | { type: 'guard.alert'; payload: GuardAlertEvent }
  | { type: 'guard.claimed'; payload: { callId: string; claimedBy: string } }
  | { type: 'call.utterance'; payload: UtteranceItem }
  | { type: 'call.level'; payload: { callId: string; ch0: number; ch1: number } }
  | { type: 'call.voice_state'; payload: { callId?: string; state: VoiceCallState } }
  | { type: 'call.task_status'; payload: { callId?: string; status: 'running' | 'completed' | 'cancelled' | 'failed'; summary?: string } }
  | { type: 'seat.promoted'; payload: { seatState: 'active_ready' } }
  | { type: 'session.superseded'; payload: { reason: string } }
  | { type: 'session.revoked'; payload: { reason: string } }
  | ({ type: 'diag.alert'; payload?: DiagWsEvent } & DiagWsEvent)
  | ({ type: 'diag.resolved'; payload?: DiagWsEvent } & DiagWsEvent)

export type WsHandler = (msg: WsMessage) => void

export function connectControlWs(onMessage: WsHandler, onStatus?: (connected: boolean) => void): () => void {
  if (typeof window === 'undefined' || typeof WebSocket === 'undefined') {
    return () => {}
  }

  let closed = false
  let timer: ReturnType<typeof setTimeout> | null = null
  let ws: WebSocket | null = null
  let consecutiveFailures = 0

  const recordWsDisconnect = (reason: string) => {
    consecutiveFailures += 1
    if (consecutiveFailures >= 3) {
      recordDiagEvent({
        level: 'error',
        component: 'ws',
        errorCode: 'ws_disconnect',
        message: `控制流 WSS 连续断连 ${consecutiveFailures} 次: ${reason}`,
      })
      void reportDiag({
        component: 'ws',
        errorCode: 'ws_disconnect',
        severity: 'warn',
        summary: `控制流 WSS 连续断连 ${consecutiveFailures} 次`,
        detail: reason,
      })
    }
  }

  const open = () => {
    if (closed) return
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    const url = `${proto}//${window.location.host}/api/v1/ws`
    try {
      ws = new WebSocket(url)
    } catch (err) {
      onStatus?.(false)
      recordWsDisconnect(err instanceof Error ? err.message : 'ws_construct_failed')
      timer = setTimeout(open, 3000)
      return
    }
    ws.onopen = () => {
      consecutiveFailures = 0
      onStatus?.(true)
    }
    ws.onclose = (ev) => {
      onStatus?.(false)
      if (!closed) {
        recordWsDisconnect(`close_code_${ev?.code ?? 0}`)
        timer = setTimeout(open, 2500)
      }
    }
    ws.onerror = () => {
      onStatus?.(false)
    }
    ws.onmessage = (ev) => {
      try {
        const parsed = JSON.parse(String(ev.data)) as WsMessage
        if (parsed && typeof parsed.type === 'string') {
          onMessage(parsed)
        }
      } catch {
        // ignore malformed frames
      }
    }
  }

  open()
  return () => {
    closed = true
    if (timer) clearTimeout(timer)
    ws?.close()
  }
}
