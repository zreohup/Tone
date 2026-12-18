import type { Dispatch, SetStateAction } from 'react'
import {
  apiFetch,
  clearMemoryDrafts,
  clearWebAuthSession,
  getWailsBridge,
  popDraftFromHost,
  setUrgentTopWindow,
  stashDraftToHost,
} from './bridge'
import { recordDiagEvent, reportDiag } from './diag'
import type { TopModalState } from './store'
import type {
  CallSteeredEvent,
  CallTransferEvent,
  GuardAlertEvent,
  LiveCallItem,
  SeatState,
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
  | ({ type: 'call.tagged'; payload?: Record<string, unknown> } & Record<string, unknown>)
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
    const isDesktopBridge = Boolean(window.go?.main?.Bridge || window.go?.toneapp?.Bridge)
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
    onEvt('tone:lock', () => cb.onLock()),
    onEvt('auth.away_locked', () => cb.onLock()),
    onEvt('auth.lock_reset', () => cb.onLogout()),
    onEvt('tone:superseded', () => cb.onLogout()),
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
        'call.tagged',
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

export interface ControlMessageSink {
  setVoiceCallState: Dispatch<SetStateAction<VoiceCallState>>
  setTopModal: Dispatch<SetStateAction<TopModalState>>
  notify: (title: string, description?: string, kind?: 'info' | 'success' | 'error') => void
  appendUtterance: (item: UtteranceItem) => void
  setAudioLevels: (levels: { ch0: number; ch1: number }) => void
  setSeatState: (state: SeatState) => void
  onForceLogout: () => void
  setDiagAlerts: Dispatch<SetStateAction<DiagWsEvent[]>>
  bumpDiagRefresh: () => void
  getSessionRole: () => string
  setDueReminders: Dispatch<SetStateAction<BriefReminderEvent[]>>
  setActiveCalls: Dispatch<SetStateAction<Record<string, LiveCallItem>>>
}

export function dispatchControlMessage(msg: WsMessage, sink: ControlMessageSink): void {
  switch (msg.type) {
    case 'guard.alert': {
      sink.setVoiceCallState('takeover')
      void setUrgentTopWindow(true)
      sink.setTopModal({ kind: 'redline', alert: msg.payload })
      break
    }
    case 'guard.claimed': {
      sink.setVoiceCallState('takeover')
      sink.setTopModal((cur) => {
        if (cur?.kind === 'redline' && cur.alert.callId === msg.payload.callId) {
          void setUrgentTopWindow(false)
          return null
        }
        return cur
      })
      sink.notify('紧急来电已接管', `接管专席 ${msg.payload.claimedBy}`)
      break
    }
    case 'call.utterance': {
      sink.appendUtterance(((msg as unknown as { payload?: UtteranceItem }).payload ?? msg) as UtteranceItem)
      sink.setVoiceCallState((cur) => (cur === 'standby' ? 'live' : cur))
      break
    }
    case 'call.voice_state': {
      sink.setVoiceCallState(msg.payload.state)
      break
    }
    case 'call.task_status': {
      if (msg.payload.status === 'running') {
        sink.setVoiceCallState((cur) => (cur === 'takeover' ? cur : 'task_running'))
      } else {
        sink.setVoiceCallState((cur) => (cur === 'task_running' ? 'live' : cur))
      }
      break
    }
    case 'call.level': {
      sink.setAudioLevels({ ch0: msg.payload.ch0, ch1: msg.payload.ch1 })
      break
    }
    case 'seat.promoted': {
      sink.setSeatState('active_ready')
      sink.notify('并发席位已转正', '当前工位已进入在线示闲状态', 'success')
      break
    }
    case 'session.superseded':
    case 'session.revoked': {
      sink.notify('会话已失效', msg.payload.reason || '账号已在其他终端登录或被吊销', 'error')
      sink.onForceLogout()
      break
    }
    case 'diag.alert': {
      const ev: DiagWsEvent = msg.payload ?? msg
      sink.setDiagAlerts((prev) => [ev, ...prev].slice(0, 20))
      sink.bumpDiagRefresh()
      const role = sink.getSessionRole()
      if (role === 'org_admin' || role === 'super_admin') {
        sink.notify('系统自检告警', `${ev.component ?? 'system'}：${ev.summary ?? ev.error_code ?? '检测到异常'}`, 'error')
      }
      break
    }
    case 'diag.resolved': {
      const ev: DiagWsEvent = msg.payload ?? msg
      sink.bumpDiagRefresh()
      const role = sink.getSessionRole()
      if (role === 'org_admin' || role === 'super_admin') {
        sink.notify('系统异常已自愈', `${ev.component ?? 'system'} 已恢复健康`, 'success')
      }
      break
    }
    case 'brief.reminder_due': {
      const ev = (msg.payload ?? msg) as BriefReminderEvent
      if (ev.brief_id) {
        sink.setDueReminders((prev) => [ev, ...prev.filter((x) => x.brief_id !== ev.brief_id)].slice(0, 10))
        sink.notify(
          '待回访提醒已到点',
          `${ev.title || ev.phone || ev.brief_id}：${ev.latest_note || '请及时跟进回拨'}`,
          'info',
        )
      }
      break
    }
    case 'call.steered':
    case 'call.transfer':
    case 'call.tagged': {
      if (typeof window !== 'undefined') {
        window.dispatchEvent(new CustomEvent(msg.type, { detail: msg.payload ?? msg }))
      }
      break
    }
    default: {
      const ev = msg as unknown as { type?: string; payload?: Record<string, unknown> } & Record<string, unknown>
      const raw = (ev.payload ?? ev) as Record<string, unknown>
      const cid = String(raw.call_id ?? raw.callId ?? '')
      if (!cid) break
      if (ev.type === 'call.active') {
        sink.setActiveCalls((prev) => ({
          ...prev,
          [cid]: { ...prev[cid], ...raw, call_id: cid, last_utterances: prev[cid]?.last_utterances } as LiveCallItem,
        }))
      } else if (ev.type === 'call.ended') {
        sink.setActiveCalls((prev) => {
          if (!(cid in prev)) return prev
          const next = { ...prev }
          delete next[cid]
          return next
        })
      }
      break
    }
  }
}

export async function performLock(args: {
  activeBriefId: string
  draftText: string
  zeroMemory: () => void
  onLocked: () => void
}): Promise<void> {
  if (args.draftText.trim()) {
    await stashDraftToHost(args.activeBriefId, args.draftText)
  }
  args.zeroMemory()
  args.onLocked()
  try {
    await apiFetch('POST', '/api/v1/rtc/presence', { state: 'away_locked' }, true)
  } catch {
    // local lock stays enforced even if offline
  }
}

export async function performUnlock(args: {
  credentialKind: 'password' | 'shift_pin' | 'sso_ticket'
  secret: string
  activeBriefId: string
  onUnlocked: (seatState: SeatState, restoredDraft: string) => void
  notify: (title: string, description?: string, kind?: 'info' | 'success' | 'error') => void
}): Promise<void> {
  const bridge = getWailsBridge()
  const res = bridge?.UnlockSession
    ? await bridge.UnlockSession({ credential_kind: args.credentialKind, secret: args.secret })
    : await apiFetch<{ unlocked: boolean; seat_state: SeatState }>(
        'POST',
        '/api/v1/auth/unlock',
        { credential_kind: args.credentialKind, secret: args.secret },
        true,
      )
  const seatState = res.seat_state || 'active_ready'
  const restored = (await popDraftFromHost(args.activeBriefId)) || ''
  args.onUnlocked(seatState, restored)
  if (seatState === 'standby_queued') {
    args.notify('已解锁并进入席位候补', '当前并发席位已满，可继续提交草稿与协同操作')
  }
}

export async function performSwitchLogout(args: {
  zeroMemory: () => void
  onCleared: () => void
}): Promise<void> {
  args.zeroMemory()
  clearMemoryDrafts()
  const bridge = getWailsBridge()
  try {
    if (bridge?.SwitchAccount) {
      await bridge.SwitchAccount()
    } else {
      await apiFetch('POST', '/api/v1/auth/logout', {}, true)
    }
  } catch {
    // proceed to login screen
  }
  args.onCleared()
  void clearWebAuthSession()
}

export function clearUrgentTop(): void {
  void setUrgentTopWindow(false)
}

export function showToast(title: string, description?: string, kind: 'info' | 'success' | 'error' = 'info'): void {
  void import('../components/liquid-glass/glass-toast')
    .then(({ toast }) => {
      if (kind === 'success') {
        toast.success(title, description ? { description } : undefined)
      } else if (kind === 'error') {
        toast.error(title, description ? { description } : undefined)
      } else {
        toast(title, description ? { description } : undefined)
      }
    })
    .catch(() => {})
}

export function startIdleLockTimer(idleTimeoutSec: number, onIdle: () => void): () => void {
  let lastActivity = Date.now()
  const bump = () => {
    lastActivity = Date.now()
  }
  const events = ['pointerdown', 'keydown', 'mousemove'] as const
  for (const ev of events) window.addEventListener(ev, bump, { passive: true })
  const timer = setInterval(() => {
    if (Date.now() - lastActivity >= idleTimeoutSec * 1000) {
      onIdle()
    }
  }, 5000)
  return () => {
    clearInterval(timer)
    for (const ev of events) window.removeEventListener(ev, bump)
  }
}
