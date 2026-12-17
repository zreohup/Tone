import { lazy, Suspense, useEffect, useState, type ReactNode } from 'react'
import '../err/biz-err'
import { apiFetch, isDesktopTarget } from '../lib/bridge'
import { formatRoleLabel } from '../lib/roles'
import { useAppStore, type AppRoute } from '../lib/store'
import { useGlassEnv } from './controls-gate'
import { GlassBadge } from './liquid-glass/glass-badge'
import { GlassTabs } from './liquid-glass/glass-tabs'
import { ToneAura, type ToneAuraState } from './tone-aura'
import { ToneMark, type ToneMarkStatus } from './tone-mark'

const QuickInitWizard = lazy(() =>
  import('../guide/quick-init').then((m) => ({ default: m.QuickInitWizard })),
)

const LICENSE_LABELS: Record<string, string> = {
  L1: '续期提醒',
  L2: '宽限期',
  L3: '已到期受限',
}

const DESKTOP_TABS: Array<{ value: AppRoute | '/admin/depts'; label: string; roles: string[] }> = [
  { value: '/workspace/phone', label: '话务工作台', roles: ['agent', 'supervisor', 'org_admin'] },
  { value: '/workspace/collab', label: '多智能体协同', roles: ['agent', 'supervisor', 'org_admin', 'auditor'] },
  { value: '/admin/users', label: '成员与终端', roles: ['org_admin', 'supervisor', 'auditor'] },
  { value: '/admin/depts', label: '部门与岗位', roles: ['org_admin', 'supervisor'] },
  { value: '/admin/routes', label: '线路与路由', roles: ['org_admin', 'supervisor'] },
  { value: '/admin/speech', label: '音色与红线', roles: ['org_admin', 'supervisor'] },
  { value: '/admin/schemas', label: '表单与排期', roles: ['org_admin', 'supervisor', 'auditor'] },
  { value: '/admin/calls', label: '外呼与质检', roles: ['org_admin', 'supervisor', 'auditor'] },
  { value: '/admin/diag', label: '系统自检与运维', roles: ['org_admin', 'super_admin'] },
]

const OPS_TABS: Array<{ value: AppRoute; label: string; roles: string[] }> = [
  { value: '/ops/tenants', label: '租户与账本', roles: ['super_admin', 'auditor'] },
  { value: '/ops/trunks', label: '号池与风控', roles: ['super_admin'] },
  { value: '/ops/licenses', label: '离线签发台', roles: ['super_admin'] },
  { value: '/admin/diag', label: '系统自检与运维', roles: ['super_admin'] },
]

export function AppShell({ children }: { children: ReactNode }) {
  const {
    session,
    route,
    navigate,
    seatState,
    wsConnected,
    callState,
    activeCalls,
    callUtterances,
    triggerLock,
    switchShiftLogout,
    onboardingOpen,
    setOnboardingOpen,
  } = useAppStore()
  const { fallbackActive } = useGlassEnv()
  const [onboardingNeeded, setOnboardingNeeded] = useState(false)

  useEffect(() => {
    if (!session || session.role !== 'org_admin') {
      setOnboardingNeeded(false)
      return
    }
    let active = true
    void apiFetch<{ ready?: boolean; has_route?: boolean; has_cred?: boolean; has_provider?: boolean }>(
      'GET',
      '/api/v1/onboarding/readiness',
      undefined,
      true,
    )
      .then((res) => {
        if (!active) return
        const hasCred = res.has_cred ?? res.has_provider
        const ready = res.ready ?? (res.has_route !== false && hasCred !== false)
        setOnboardingNeeded(!ready)
      })
      .catch(() => {
        // readiness check is advisory; never block workspace navigation
      })
    return () => {
      active = false
    }
  }, [session])

  if (!session) {
    return <main className="min-h-screen bg-[#080C14]">{children}</main>
  }

  const allTabs =
    session.role === 'super_admin'
      ? OPS_TABS
      : [...DESKTOP_TABS, ...OPS_TABS]

  const visibleTabs = allTabs.filter((tab) => {
    if (tab.value === '/workspace/collab' && session.edition === 'cloud' && !session.flagshipCollab) {
      return false
    }
    if (tab.value === '/workspace/phone' && !isDesktopTarget()) {
      return false
    }
    return tab.roles.includes(session.role)
  })

  const showLicenseBanner =
    session.role !== 'agent' && session.licenseLevel !== 'L0'

  const seatBadgeText =
    seatState === 'active_ready'
      ? '示闲'
      : seatState === 'standby_queued'
        ? '候补'
        : seatState === 'away_locked'
          ? '锁屏'
          : '离线'

  const liveCallList = Object.values(activeCalls)
  const hasActiveCall = liveCallList.length > 0 || callState === 'IN_CALL' || callState === 'RINGING'
  const toneMarkStatus: ToneMarkStatus = hasActiveCall
    ? 'active'
    : seatState === 'offline' && !wsConnected
      ? 'offline'
      : 'ready'

  const auraState: ToneAuraState = (() => {
    if (liveCallList.some((c) => c.needs_attention || (c.guard_hits ?? 0) > 0)) {
      return 'attention'
    }
    if (liveCallList.length > 0) {
      let latestChannel: 0 | 1 | null = null
      let latestSeq = -1
      for (const call of liveCallList) {
        const items = callUtterances[call.call_id] ?? call.last_utterances ?? []
        const last = items[items.length - 1]
        if (last && last.seq >= latestSeq) {
          latestSeq = last.seq
          latestChannel = last.channel
        }
      }
      return latestChannel === 0 ? 'speaking' : 'listening'
    }
    if (callState === 'IN_CALL') return 'speaking'
    if (callState === 'RINGING') return 'listening'
    return 'idle'
  })()

  return (
    <div className="flex min-h-screen flex-col bg-[#080C14] text-slate-100">
      <ToneAura state={auraState} scope="viewport" liteMode={fallbackActive} />
      {showLicenseBanner && (
        <div
          role="status"
          className="border-b border-amber-500/30 bg-amber-500/15 px-4 py-1.5 text-center text-xs font-medium text-amber-200"
        >
          授权状态（{LICENSE_LABELS[session.licenseLevel] ?? '提醒'}）：距到期或宽限截止剩余 {session.licenseDaysLeft} 天（呼入与红线人工接管永久畅通）
        </div>
      )}

      {onboardingNeeded && (
        <div
          role="status"
          className="flex flex-wrap items-center justify-between gap-2 border-b border-sky-500/25 bg-sky-500/10 px-4 py-2 text-xs text-sky-100"
        >
          <span>当前机构尚未完成语音线路或模型算力开通，可随时通过 4 步向导快速完成配置与试拨验收。</span>
          <button
            type="button"
            onClick={() => setOnboardingOpen(true)}
            className="rounded-full bg-sky-600 px-3 py-1 text-xs font-semibold text-white hover:bg-sky-500"
          >
            打开开通向导
          </button>
        </div>
      )}

      <header className="flex h-16 shrink-0 items-center justify-between gap-4 border-b border-white/10 bg-[#0b1120] px-4">
        <div className="flex items-center gap-3">
          <ToneMark size={32} status={toneMarkStatus} variant="lime-on-dark" />
          <div className="leading-tight">
            <div className="flex items-center gap-1.5 text-xs font-semibold text-white">
              <span className="tracking-tight text-[#C4F82A]">Tone</span>
              <span className="text-slate-500">·</span>
              <span>{session.tenantName}</span>
            </div>
            <div className="text-[11px] text-slate-400">
              {session.displayName} · {formatRoleLabel(session.role)}
            </div>
          </div>
        </div>

        <div className="min-w-0 flex-1 overflow-x-auto">
          {visibleTabs.length > 0 && (
            <GlassTabs
              size="sm"
              aria-label="主工作区导航"
              value={visibleTabs.some((t) => t.value === route) ? route : visibleTabs[0].value}
              onValueChange={(v) => navigate(v as AppRoute)}
              options={visibleTabs.map((t) => ({ value: t.value, label: t.label }))}
            />
          )}
        </div>

        <div className="flex shrink-0 items-center gap-2.5">
          <GlassBadge tint={0.45}>
            {fallbackActive ? `${seatBadgeText}·轻量` : seatBadgeText}
          </GlassBadge>
          <button
            type="button"
            onClick={() => void triggerLock()}
            className="h-9 rounded-full border border-white/15 bg-white/[0.04] px-3 text-xs text-slate-200 hover:bg-white/[0.1]"
          >
            离席锁屏
          </button>
          <button
            type="button"
            onClick={() => void switchShiftLogout()}
            className="h-9 rounded-full border border-white/10 px-3 text-xs text-slate-400 hover:text-white"
          >
            退出
          </button>
        </div>
      </header>

      <main className="flex-1 overflow-y-auto p-4">{children}</main>

      {onboardingOpen && (
        <Suspense fallback={null}>
          <QuickInitWizard
            onClose={() => setOnboardingOpen(false)}
            onCompleted={() => {
              setOnboardingOpen(false)
              setOnboardingNeeded(false)
            }}
          />
        </Suspense>
      )}
    </div>
  )
}
