import type { GuardAlertEvent, UtteranceItem, VoiceCallState } from './types'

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

export type WsHandler = (msg: WsMessage) => void

export function connectControlWs(onMessage: WsHandler, onStatus?: (connected: boolean) => void): () => void {
  if (typeof window === 'undefined' || typeof WebSocket === 'undefined') {
    return () => {}
  }

  let closed = false
  let timer: ReturnType<typeof setTimeout> | null = null
  let ws: WebSocket | null = null

  const open = () => {
    if (closed) return
    const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    const url = `${proto}//${window.location.host}/api/v1/ws`
    try {
      ws = new WebSocket(url)
    } catch {
      onStatus?.(false)
      timer = setTimeout(open, 3000)
      return
    }
    ws.onopen = () => onStatus?.(true)
    ws.onclose = () => {
      onStatus?.(false)
      if (!closed) {
        timer = setTimeout(open, 2500)
      }
    }
    ws.onerror = () => onStatus?.(false)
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
