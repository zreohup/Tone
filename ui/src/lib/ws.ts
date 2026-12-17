import { recordDiagEvent, reportDiag } from './diag'
import type {
  CallSteeredEvent,
  CallTransferEvent,
  GuardAlertEvent,
  LiveCallItem,
  UtteranceItem,
  VoiceCallState,
} from './types'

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

export interface BriefReminderEvent {
  brief_id: string
  call_id?: string
  title?: string
  phone?: string
  latest_note?: string
  remind_at?: string
  auto_callback?: boolean
  server_ts?: number
}

export type WsMessage =
  | { type: 'guard.alert'; payload: GuardAlertEvent }
  | { type: 'guard.claimed'; payload: { callId: string; claimedBy: string } }
  | { type: 'call.utterance'; payload: UtteranceItem }
  | ({ type: 'call.active'; payload?: Partial<LiveCallItem> } & Partial<LiveCallItem>)
  | ({ type: 'call.ended'; payload?: { call_id?: string; callId?: string } } & { call_id?: string; callId?: string })
  | { type: 'call.level'; payload: { callId: string; ch0: number; ch1: number } }
  | { type: 'call.voice_state'; payload: { callId?: string; state: VoiceCallState } }
  | { type: 'call.task_status'; payload: { callId?: string; status: 'running' | 'completed' | 'cancelled' | 'failed'; summary?: string } }
  | { type: 'seat.promoted'; payload: { seatState: 'active_ready' } }
  | { type: 'session.superseded'; payload: { reason: string } }
  | { type: 'session.revoked'; payload: { reason: string } }
  | ({ type: 'diag.alert'; payload?: DiagWsEvent } & DiagWsEvent)
  | ({ type: 'diag.resolved'; payload?: DiagWsEvent } & DiagWsEvent)
  | ({ type: 'brief.reminder_due'; payload?: BriefReminderEvent } & Partial<BriefReminderEvent>)
  | ({ type: 'call.steered'; payload?: CallSteeredEvent } & Partial<CallSteeredEvent>)
  | ({ type: 'call.transfer'; payload?: CallTransferEvent } & Partial<CallTransferEvent>)
  | { type: 'ws.hello'; conn_id?: string; payload?: { conn_id?: string } }
  | { type: 'ws.ready'; conn_id?: string; payload?: { conn_id?: string } }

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

  const open = async () => {
    if (closed) return
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    let url = `${proto}//${window.location.host}/api/v1/ws`
    const isDesktopBridge = Boolean(window.go?.main?.Bridge || window.go?.voxapp?.Bridge)
    if (!isDesktopBridge) {
      try {
        const popMod = await import('./web-pop')
        const tok = popMod.getWebAccessToken()
        if (tok) {
          const params = new URLSearchParams({ token: tok })
          if (popMod.isWebCryptoAvailable()) {
            const popHdr = await popMod.signWebPoPHeader('GET', '/api/v1/ws', '', 'BOOTSTRAP')
            params.set('pop', popHdr)
          }
          url = `${url}?${params.toString()}`
        }
      } catch {
        // proceed with plain WS URL if WebCrypto unavailable
      }
    }
    if (closed) return
    try {
      ws = new WebSocket(url)
    } catch (err) {
      onStatus?.(false)
      recordWsDisconnect(err instanceof Error ? err.message : 'ws_construct_failed')
      timer = setTimeout(() => void open(), 3000)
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
        timer = setTimeout(() => void open(), 2500)
      }
    }
    ws.onerror = () => {
      onStatus?.(false)
    }
    ws.onmessage = (ev) => {
      try {
        const parsed = JSON.parse(String(ev.data)) as WsMessage
        if (parsed && typeof parsed.type === 'string') {
          if (parsed.type === 'ws.hello' || parsed.type === 'ws.ready') {
            const cid = parsed.conn_id ?? parsed.payload?.conn_id ?? ''
            if (cid && !isDesktopBridge) {
              void import('./web-pop').then((m) => m.setWebSessionConnId(cid)).catch(() => {})
            }
          }
          onMessage(parsed)
        }
      } catch {
        // ignore malformed frames
      }
    }
  }

  void open()
  return () => {
    closed = true
    if (timer) clearTimeout(timer)
    ws?.close()
  }
}

export interface WailsEventCallbacks {
  onLock: () => void
  onLogout: () => void
  onWsReady: () => void
  onMessage: WsHandler
}

export function attachWailsEvents(cb: WailsEventCallbacks): () => void {
  const onEvt = typeof window !== 'undefined' ? window.runtime?.EventsOn : undefined
  if (!onEvt) return () => {}

  const parseRaw = (raw: unknown): Record<string, unknown> => {
    if (typeof raw === 'string') return JSON.parse(raw) as Record<string, unknown>
    return (raw ?? {}) as Record<string, unknown>
  }

  const offs = [
    onEvt('vox:lock', () => cb.onLock()),
    onEvt('auth.away_locked', () => cb.onLock()),
    onEvt('auth.lock_reset', () => cb.onLogout()),
    onEvt('vox:superseded', () => cb.onLogout()),
    onEvt('session.superseded', () => cb.onLogout()),
    onEvt('ws.ready', () => cb.onWsReady()),
    ...(
      [
        'guard.alert',
        'guard.claimed',
        'call.active',
        'call.ended',
        'call.utterance',
        'call.voice_state',
        'call.task_status',
        'call.level',
        'seat.promoted',
        'diag.alert',
        'diag.resolved',
        'brief.reminder_due',
        'call.steered',
        'call.transfer',
      ] as const
    ).map((type) =>
      onEvt(type, (raw) => {
        try {
          const frame = parseRaw(raw)
          const payload = 'payload' in frame ? frame.payload : frame
          cb.onMessage({ type, payload } as WsMessage)
        } catch {
          // ignore malformed frame
        }
      }),
    ),
  ]

  return () => {
    for (const off of offs) off?.()
  }
}
