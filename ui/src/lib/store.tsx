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
import type { BriefReminderEvent, DiagWsEvent } from './ws'

const loadDiag = () => import('./diag')
const loadWs = () => import('./ws')
const isDesktopEnv = () => typeof __TONE_TARGET__ !== 'undefined' && __TONE_TARGET__ === 'desktop'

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
  if (s.role === 'agent') return isDesktopEnv() ? '/workspace/phone' : '/workspace/collab'
  if (s.role === 'supervisor') return isDesktopEnv() ? '/workspace/phone' : '/workspace/collab'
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
    edition: isDesktopEnv() ? 'onprem' : 'cloud',
    brandName: 'Tone 企业语音协同工作台',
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
      void loadWs()
        .then((m) => m.showToast(title, description, kind))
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
        void loadWs().then((m) => m.clearUrgentTop())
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
    if (!session || locked || callState !== 'IDLE') return
    const { performLock } = await loadWs()
    await performLock({
      activeBriefId,
      draftText,
      zeroMemory: () => playerRef.current?.zeroMemory(),
      onLocked: () => {
        setTopModal(null)
        setLocked(true)
        setSeatState('away_locked')
      },
    })
  }, [session, locked, callState, draftText, activeBriefId])

  const unlockSession = useCallback(
    async (credentialKind: 'password' | 'shift_pin' | 'sso_ticket', secret: string) => {
      const { performUnlock } = await loadWs()
      await performUnlock({
        credentialKind,
        secret,
        activeBriefId,
        notify,
        onUnlocked: (nextSeat, restored) => {
          setLocked(false)
          setSeatState(nextSeat)
          if (restored) setDraftText(restored)
        },
      })
    },
    [activeBriefId, notify],
  )

  const switchShiftLogout = useCallback(async () => {
    setDraftText('')
    setTopModal(null)
    setLocked(false)
    const { performSwitchLogout } = await loadWs()
    await performSwitchLogout({
      zeroMemory: () => playerRef.current?.zeroMemory(),
      onCleared: () => {
        setSessionState(null)
        setSeatState('offline')
        setVoiceCallState('standby')
        setDueReminders([])
        setActiveCalls({})
        setCallUtterances({})
        setRoute('/login')
      },
    })
  }, [])

  // Sync active call state to Go idle monitor so RINGING/IN_CALL freezes 180s lock timer
  useEffect(() => {
    if (typeof window === 'undefined') return
    ;(window.go?.main?.Bridge ?? window.go?.toneapp?.Bridge)?.SetCallState?.(callState)
  }, [callState])

  // Install global window error & unhandledrejection diagnostic hooks asynchronously
  useEffect(() => {
    let disposed = false
    let cleanup: (() => void) | undefined
    void loadDiag()
      .then((m) => {
        if (!disposed) cleanup = m.installGlobalDiagHooks()
      })
      .catch(() => {})
    return () => {
      disposed = true
      cleanup?.()
    }
  }, [])

  // Sync auth context to browser diagnostic reporter asynchronously
  useEffect(() => {
    let disposed = false
    void loadDiag()
      .then((m) => {
        if (!disposed) m.setDiagContext({ authenticated: Boolean(session) })
      })
      .catch(() => {})
    return () => {
      disposed = true
    }
  }, [session])

  const controlSink = useMemo(
    () => ({
      setVoiceCallState,
      setTopModal,
      notify,
      appendUtterance,
      setAudioLevels,
      setSeatState,
      onForceLogout: () => void switchShiftLogout(),
      setDiagAlerts,
      bumpDiagRefresh: () => setDiagRefreshTick((n) => n + 1),
      getSessionRole: () => sessionRoleRef.current,
      setDueReminders,
      setActiveCalls,
    }),
    [appendUtterance, notify, switchShiftLogout],
  )

  // Subscribe to Wails native idle/lock and guard events when running inside cmd/toneapp
  useEffect(() => {
    if (typeof window === 'undefined' || !window.runtime?.EventsOn) return
    let disposed = false
    let detach: (() => void) | null = null
    void loadWs().then((m) => {
      if (disposed) return
      detach = m.attachWailsEvents({
        onLock: () => void triggerLock(),
        onLogout: () => void switchShiftLogout(),
        onWsReady: () => setWsConnected(true),
        onMessage: (msg) => m.dispatchControlMessage(msg, controlSink),
      })
    })
    return () => {
      disposed = true
      detach?.()
    }
  }, [triggerLock, switchShiftLogout, controlSink])

  // Web fallback 180s non-call idle lock timer (frozen whenever RINGING or IN_CALL)
  useEffect(() => {
    if (!session || locked || callState !== 'IDLE') return
    let disposed = false
    let stop: (() => void) | null = null
    void loadWs().then((m) => {
      if (!disposed) stop = m.startIdleLockTimer(idleTimeoutSec, () => void triggerLock())
    })
    return () => {
      disposed = true
      stop?.()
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
    void loadWs().then((m) => {
      if (disposed) return
      disconnectWs = m.connectControlWs((msg) => m.dispatchControlMessage(msg, controlSink), setWsConnected)
    })
    return () => {
      disposed = true
      disconnectWs?.()
    }
  }, [session, controlSink])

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
