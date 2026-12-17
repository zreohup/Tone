import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import type { StereoRingPlayer, TrackSoloMode } from './audio-player'
import {
  apiFetch,
  clearMemoryDrafts,
  clearWebAuthSession,
  getWailsBridge,
  isDesktopTarget,
  popDraftFromHost,
  setUrgentTopWindow,
  stashDraftToHost,
} from './bridge'
import { installGlobalDiagHooks, setDiagContext } from './diag'
import type {
  CallState,
  GuardAlertEvent,
  LiveCallItem,
  McpApprovalItem,
  MetaView,
  SeatState,
  SessionView,
  UtteranceItem,
  VoiceCallState,
} from './types'
import type { BriefReminderEvent, DiagWsEvent, WsMessage } from './ws'

export type AppRoute =
  | '/connect'
  | '/login'
  | '/bootstrap'
  | '/force-password'
  | '/workspace/phone'
  | '/workspace/collab'
  | '/admin/users'
  | '/admin/devices'
  | '/admin/depts'
  | '/admin/routes'
  | '/admin/speech'
  | '/admin/schemas'
  | '/admin/calls'
  | '/admin/diag'
  | '/ops/tenants'
  | '/ops/trunks'
  | '/ops/licenses'

export type TopModalState =
  | { kind: 'redline'; alert: GuardAlertEvent }
  | { kind: 'mcp_approval'; item: McpApprovalItem }
  | { kind: 'voice_unlock'; callId: string; utteranceSeq: number; onUnlocked: () => void }
  | {
      kind: 'confirm_slide'
      title: string
      description: string
      confirmLabel: string
      danger?: boolean
      onConfirm: () => Promise<void>
    }
  | {
      kind: 'enroll'
      fpPrefix: string
      enrollTicket?: string
      tenantCode?: string
      login?: string
      expiresInSec?: number
      attemptsLeft?: number
    }
  | { kind: 'reset_req' }
  | null

export interface PlayerHandle {
  setOnTick: (cb?: (ms: number) => void) => void
  setSoloMode: (mode: TrackSoloMode) => void
  loadAndPlay: (callId: string, durationSec: number, startMs?: number) => Promise<void>
  jumpToRange: (startMs: number, endMs: number) => void
  pause: () => void
  zeroMemory: () => void
}

function createLazyPlayer(): PlayerHandle {
  let inner: StereoRingPlayer | null = null
  let pendingTick: ((ms: number) => void) | undefined
  let pendingSolo: TrackSoloMode = 'both'
  const ensure = async (): Promise<StereoRingPlayer> => {
    if (!inner) {
      const mod = await import('./audio-player')
      inner = new mod.StereoRingPlayer(pendingTick)
      inner.setSoloMode(pendingSolo)
    }
    return inner
  }
  return {
    setOnTick: (cb) => {
      pendingTick = cb
      inner?.setOnTick(cb)
    },
    setSoloMode: (mode) => {
      pendingSolo = mode
      inner?.setSoloMode(mode)
    },
    loadAndPlay: async (callId, durationSec, startMs = 0) => {
      const p = await ensure()
      await p.loadAndPlay(callId, durationSec, startMs)
    },
    jumpToRange: (startMs, endMs) => {
      if (inner) {
        inner.jumpToRange(startMs, endMs)
      } else {
        void ensure().then((p) => p.jumpToRange(startMs, endMs))
      }
    },
    pause: () => {
      inner?.pause()
    },
    zeroMemory: () => {
      inner?.zeroMemory()
    },
  }
}

interface StoreContextValue {
  meta: MetaView | null
  setMeta: (m: MetaView | null) => void
  session: SessionView | null
  setSession: (s: SessionView | null) => void
  route: AppRoute
  navigate: (next: AppRoute) => void
  locked: boolean
  triggerLock: () => Promise<void>
  unlockSession: (credentialKind: 'password' | 'shift_pin' | 'sso_ticket', secret: string) => Promise<void>
  switchShiftLogout: () => Promise<void>
  callState: CallState
  setCallState: (state: CallState) => void
  voiceCallState: VoiceCallState
  setVoiceCallState: (state: VoiceCallState) => void
  seatState: SeatState
  setSeatState: (state: SeatState) => void
  wsConnected: boolean
  liveUtterances: UtteranceItem[]
  appendUtterance: (item: UtteranceItem) => void
  activeCalls: Record<string, LiveCallItem>
  callUtterances: Record<string, UtteranceItem[]>
  audioLevels: { ch0: number; ch1: number }
  topModal: TopModalState
  openModal: (modal: TopModalState) => void
  closeModal: () => void
  draftText: string
  setDraftText: (val: string) => void
  activeBriefId: string
  setActiveBriefId: (id: string) => void
  player: PlayerHandle
  notify: (title: string, description?: string, kind?: 'info' | 'success' | 'error') => void
  idleTimeoutSec: number
  setIdleTimeoutSec: (sec: number) => void
  targetCollabRoomId: string
  setTargetCollabRoomId: (roomId: string) => void
  diagAlerts: DiagWsEvent[]
  diagRefreshTick: number
  dueReminders: BriefReminderEvent[]
  dismissReminder: (briefId: string) => void
  onboardingOpen: boolean
  setOnboardingOpen: (open: boolean) => void
}

const StoreContext = createContext<StoreContextValue | null>(null)

export function useAppStore(): StoreContextValue {
  const ctx = useContext(StoreContext)
  if (!ctx) {
    throw new Error('useAppStore must be used inside AppStoreProvider')
  }
  return ctx
}

export function defaultRouteForSession(s: SessionView): AppRoute {
  if (s.scope === 'pwd_reset_only' || s.mustChangePwd) return '/force-password'
  if (s.role === 'super_admin') return '/ops/tenants'
  if (s.role === 'agent') return isDesktopTarget() ? '/workspace/phone' : '/workspace/collab'
  if (s.role === 'supervisor') return isDesktopTarget() ? '/workspace/phone' : '/workspace/collab'
  if (s.role === 'org_admin') return '/admin/users'
  if (s.role === 'auditor') return '/admin/calls'
  return '/admin/users'
}

function initialRouteFromHash(): AppRoute {
  if (typeof window !== 'undefined') {
    const hash = window.location.hash || ''
    if (hash.startsWith('#/bootstrap')) return '/bootstrap'
    if (hash.startsWith('#/login')) return '/login'
  }
  return '/connect'
}

export function AppStoreProvider({ children }: { children: ReactNode }) {
  const [meta, setMeta] = useState<MetaView | null>({
    serverUrl: typeof window !== 'undefined' ? window.location.origin : 'https://127.0.0.1:8080',
    tenantCode: 'local',
    edition: isDesktopTarget() ? 'onprem' : 'cloud',
    brandName: 'Vox 企业协同平台',
    minClientMajor: 1,
    clientMajor: 1,
    certPinned: true,
    certFingerprint: 'SHA256:9F4E:2A18:B7C0:5512',
    discoverySource: 'endpoint_json',
  })
  const [session, setSessionState] = useState<SessionView | null>(null)
  const [route, setRoute] = useState<AppRoute>(initialRouteFromHash)
  const [onboardingOpen, setOnboardingOpen] = useState(false)
  const [locked, setLocked] = useState(false)
  const [callState, setCallState] = useState<CallState>('IDLE')
  const [voiceCallState, setVoiceCallState] = useState<VoiceCallState>('standby')
  const [seatState, setSeatState] = useState<SeatState>('offline')
  const [wsConnected, setWsConnected] = useState(false)
  const [liveUtterances, setLiveUtterances] = useState<UtteranceItem[]>([])
  const [activeCalls, setActiveCalls] = useState<Record<string, LiveCallItem>>({})
  const [callUtterances, setCallUtterances] = useState<Record<string, UtteranceItem[]>>({})
  const [audioLevels, setAudioLevels] = useState({ ch0: 0.12, ch1: 0.08 })
  const [topModal, setTopModal] = useState<TopModalState>(null)
  const [draftText, setDraftText] = useState('')
  const [activeBriefId, setActiveBriefId] = useState('brief-default')
  const [idleTimeoutSec, setIdleTimeoutSec] = useState(180)
  const [targetCollabRoomId, setTargetCollabRoomId] = useState('')
  const [diagAlerts, setDiagAlerts] = useState<DiagWsEvent[]>([])
  const [diagRefreshTick, setDiagRefreshTick] = useState(0)
  const [dueReminders, setDueReminders] = useState<BriefReminderEvent[]>([])
  const sessionRoleRef = useRef<string>('')
  sessionRoleRef.current = session?.role ?? ''

  const playerRef = useRef<PlayerHandle | null>(null)
  if (!playerRef.current) {
    playerRef.current = createLazyPlayer()
  }

  const notify = useCallback(
    (title: string, description?: string, kind: 'info' | 'success' | 'error' = 'info') => {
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
    },
    [],
  )

  const navigate = useCallback((next: AppRoute) => {
    setRoute(next)
  }, [])

  const dismissReminder = useCallback((briefId: string) => {
    setDueReminders((prev) => prev.filter((r) => r.brief_id !== briefId))
  }, [])

  const setSession = useCallback((next: SessionView | null) => {
    setSessionState(next)
    if (next) {
      setSeatState(next.seatState)
      setRoute(defaultRouteForSession(next))
    } else {
      setSeatState('offline')
      setLocked(false)
    }
  }, [])

  const openModal = useCallback((modal: TopModalState) => {
    setTopModal((current) => {
      // F-030 emergency redline alert always preempts ordinary modals in the single top modal slot
      if (current?.kind === 'redline' && modal && modal.kind !== 'redline') {
        return current
      }
      return modal
    })
  }, [])

  const closeModal = useCallback(() => {
    setTopModal((current) => {
      if (current?.kind === 'redline') {
        void setUrgentTopWindow(false)
      }
      return null
    })
  }, [])

  const appendUtterance = useCallback((item: UtteranceItem) => {
    const r = item as UtteranceItem & { call_id?: string; start_ms?: number; end_ms?: number }
    const cid = r.callId || r.call_id || ''
    const u =
      cid === r.callId && r.startMs !== undefined
        ? r
        : { ...r, callId: cid, startMs: r.startMs ?? r.start_ms ?? 0, endMs: r.endMs ?? r.end_ms ?? 0 }
    setLiveUtterances((prev) => [...prev.slice(-199), u])
    if (!cid) return
    setCallUtterances((prev) => ({ ...prev, [cid]: [...(prev[cid] ?? []).slice(-59), u] }))
    setActiveCalls((prev) =>
      prev[cid]
        ? { ...prev, [cid]: { ...prev[cid], last_utterances: [...(prev[cid].last_utterances ?? []).slice(-59), u] } }
        : prev,
    )
  }, [])

  const triggerLock = useCallback(async () => {
    if (!session || locked) return
    if (callState !== 'IDLE') return
    if (draftText.trim()) {
      await stashDraftToHost(activeBriefId, draftText)
    }
    playerRef.current?.zeroMemory()
    setTopModal(null)
    setLocked(true)
    setSeatState('away_locked')
    try {
      await apiFetch('POST', '/api/v1/rtc/presence', { state: 'away_locked' }, true)
    } catch {
      // local lock stays enforced even if offline
    }
  }, [session, locked, callState, draftText, activeBriefId])

  const unlockSession = useCallback(
    async (credentialKind: 'password' | 'shift_pin' | 'sso_ticket', secret: string) => {
      const bridge = getWailsBridge()
      const res = bridge?.UnlockSession
        ? await bridge.UnlockSession({ credential_kind: credentialKind, secret })
        : await apiFetch<{ unlocked: boolean; seat_state: SeatState }>(
            'POST',
            '/api/v1/auth/unlock',
            { credential_kind: credentialKind, secret },
            true,
          )
      setLocked(false)
      setSeatState(res.seat_state || 'active_ready')
      const restored = await popDraftFromHost(activeBriefId)
      if (restored) {
        setDraftText(restored)
      }
      if (res.seat_state === 'standby_queued') {
        notify('已解锁并进入席位候补', '当前并发席位已满，可继续提交草稿与协同操作')
      }
    },
    [activeBriefId, notify],
  )

  const switchShiftLogout = useCallback(async () => {
    playerRef.current?.zeroMemory()
    clearMemoryDrafts()
    setDraftText('')
    setTopModal(null)
    setLocked(false)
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
    setSessionState(null)
    setSeatState('offline')
    setVoiceCallState('standby')
    setDueReminders([])
    setActiveCalls({})
    setCallUtterances({})
    void clearWebAuthSession()
    setRoute('/login')
  }, [])

  // Sync active call state to Go idle monitor so RINGING/IN_CALL freezes 180s lock timer
  useEffect(() => {
    getWailsBridge()?.SetCallState?.(callState)
  }, [callState])

  // Install global window error & unhandledrejection diagnostic hooks
  useEffect(() => installGlobalDiagHooks(), [])

  // Sync auth context to browser diagnostic reporter
  useEffect(() => {
    setDiagContext({ authenticated: Boolean(session) })
  }, [session])

  const handleControlMessage = useCallback(
    (msg: WsMessage) => {
      switch (msg.type) {
        case 'guard.alert': {
          setVoiceCallState('takeover')
          void setUrgentTopWindow(true)
          setTopModal({ kind: 'redline', alert: msg.payload })
          break
        }
        case 'guard.claimed': {
          setVoiceCallState('takeover')
          setTopModal((cur) => {
            if (cur?.kind === 'redline' && cur.alert.callId === msg.payload.callId) {
              void setUrgentTopWindow(false)
              return null
            }
            return cur
          })
          notify('紧急来电已接管', `接管专席 ${msg.payload.claimedBy}`)
          break
        }
        case 'call.utterance': {
          appendUtterance(((msg as unknown as { payload?: UtteranceItem }).payload ?? msg) as UtteranceItem)
          setVoiceCallState((cur) => (cur === 'standby' ? 'live' : cur))
          break
        }
        case 'call.voice_state': {
          setVoiceCallState(msg.payload.state)
          break
        }
        case 'call.task_status': {
          if (msg.payload.status === 'running') {
            setVoiceCallState((cur) => (cur === 'takeover' ? cur : 'task_running'))
          } else {
            setVoiceCallState((cur) => (cur === 'task_running' ? 'live' : cur))
          }
          break
        }
        case 'call.level': {
          setAudioLevels({ ch0: msg.payload.ch0, ch1: msg.payload.ch1 })
          break
        }
        case 'seat.promoted': {
          setSeatState('active_ready')
          notify('并发席位已转正', '当前工位已进入在线示闲状态', 'success')
          break
        }
        case 'session.superseded':
        case 'session.revoked': {
          notify('会话已失效', msg.payload.reason || '账号已在其他终端登录或被吊销', 'error')
          void switchShiftLogout()
          break
        }
        case 'diag.alert': {
          const ev: DiagWsEvent = msg.payload ?? msg
          setDiagAlerts((prev) => [ev, ...prev].slice(0, 20))
          setDiagRefreshTick((n) => n + 1)
          const role = sessionRoleRef.current
          if (role === 'org_admin' || role === 'super_admin') {
            notify('系统自检告警', `${ev.component ?? 'system'}：${ev.summary ?? ev.error_code ?? '检测到异常'}`, 'error')
          }
          break
        }
        case 'diag.resolved': {
          const ev: DiagWsEvent = msg.payload ?? msg
          setDiagRefreshTick((n) => n + 1)
          const role = sessionRoleRef.current
          if (role === 'org_admin' || role === 'super_admin') {
            notify('系统异常已自愈', `${ev.component ?? 'system'} 已恢复健康`, 'success')
          }
          break
        }
        case 'brief.reminder_due': {
          const ev = (msg.payload ?? msg) as BriefReminderEvent
          if (ev.brief_id) {
            setDueReminders((prev) => [ev, ...prev.filter((x) => x.brief_id !== ev.brief_id)].slice(0, 10))
            notify(
              '待回访提醒已到点',
              `${ev.title || ev.phone || ev.brief_id}：${ev.latest_note || '请及时跟进回拨'}`,
              'info',
            )
          }
          break
        }
        case 'call.steered':
        case 'call.transfer': {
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
            setActiveCalls((prev) => ({
              ...prev,
              [cid]: { ...prev[cid], ...raw, call_id: cid, last_utterances: prev[cid]?.last_utterances } as LiveCallItem,
            }))
          } else if (ev.type === 'call.ended') {
            setActiveCalls((prev) => {
              if (!(cid in prev)) return prev
              const next = { ...prev }
              delete next[cid]
              return next
            })
          }
          break
        }
      }
    },
    [appendUtterance, notify, switchShiftLogout],
  )

  // Subscribe to Wails native idle/lock and guard events when running inside cmd/voxapp
  useEffect(() => {
    if (typeof window === 'undefined' || !window.runtime?.EventsOn) return
    let disposed = false
    let detach: (() => void) | null = null
    void import('./ws').then(({ attachWailsEvents }) => {
      if (disposed) return
      detach = attachWailsEvents({
        onLock: () => void triggerLock(),
        onLogout: () => void switchShiftLogout(),
        onWsReady: () => setWsConnected(true),
        onMessage: handleControlMessage,
      })
    })
    return () => {
      disposed = true
      detach?.()
    }
  }, [triggerLock, switchShiftLogout, handleControlMessage])

  // Web fallback 180s non-call idle lock timer (frozen whenever RINGING or IN_CALL)
  useEffect(() => {
    if (!session || locked || callState !== 'IDLE') return
    let lastActivity = Date.now()
    const bump = () => {
      lastActivity = Date.now()
    }
    const events = ['pointerdown', 'keydown', 'mousemove'] as const
    for (const ev of events) window.addEventListener(ev, bump, { passive: true })
    const timer = setInterval(() => {
      if (Date.now() - lastActivity >= idleTimeoutSec * 1000) {
        void triggerLock()
      }
    }, 5000)
    return () => {
      clearInterval(timer)
      for (const ev of events) window.removeEventListener(ev, bump)
    }
  }, [session, locked, callState, idleTimeoutSec, triggerLock])

  // Control plane WebSocket subscription
  useEffect(() => {
    if (!session) {
      setWsConnected(false)
      return
    }
    let disposed = false
    let disconnectWs: (() => void) | null = null
    void import('./ws').then(({ connectControlWs }) => {
      if (disposed) return
      disconnectWs = connectControlWs(handleControlMessage, setWsConnected)
    })
    return () => {
      disposed = true
      disconnectWs?.()
    }
  }, [session, handleControlMessage])

  const value = useMemo<StoreContextValue>(
    () => ({
      meta,
      setMeta,
      session,
      setSession,
      route,
      navigate,
      locked,
      triggerLock,
      unlockSession,
      switchShiftLogout,
      callState,
      setCallState,
      voiceCallState,
      setVoiceCallState,
      seatState,
      setSeatState,
      wsConnected,
      liveUtterances,
      appendUtterance,
      activeCalls,
      callUtterances,
      audioLevels,
      topModal,
      openModal,
      closeModal,
      draftText,
      setDraftText,
      activeBriefId,
      setActiveBriefId,
      player: playerRef.current!,
      notify,
      idleTimeoutSec,
      setIdleTimeoutSec,
      targetCollabRoomId,
      setTargetCollabRoomId,
      diagAlerts,
      diagRefreshTick,
      dueReminders,
      dismissReminder,
      onboardingOpen,
      setOnboardingOpen,
    }),
    [
      meta,
      session,
      setSession,
      route,
      navigate,
      locked,
      triggerLock,
      unlockSession,
      switchShiftLogout,
      callState,
      voiceCallState,
      seatState,
      wsConnected,
      liveUtterances,
      appendUtterance,
      activeCalls,
      callUtterances,
      audioLevels,
      topModal,
      openModal,
      closeModal,
      draftText,
      activeBriefId,
      notify,
      idleTimeoutSec,
      targetCollabRoomId,
      diagAlerts,
      diagRefreshTick,
      dueReminders,
      dismissReminder,
      onboardingOpen,
    ],
  )

  return <StoreContext.Provider value={value}>{children}</StoreContext.Provider>
}
