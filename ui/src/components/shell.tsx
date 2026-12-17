import { lazy, Suspense, useEffect, useState, type ReactNode } from 'react'
import '../err/biz-err'
import { apiFetch, isDesktopTarget } from '../lib/bridge'
import { formatRoleLabel } from '../lib/roles'
import { useAppStore, type AppRoute } from '../lib/store'
import { BootScreen } from './boot'
import { useGlassEnv } from './controls-gate'
import { GlassBadge } from './liquid-glass/glass-badge'
import { ToneAura, type ToneAuraState } from './tone-aura'
import { ToneMark, type ToneMarkStatus } from './tone-mark'

const QuickInitWizard = lazy(() =>
  import('../guide/quick-init').then((m) => ({ default: m.QuickInitWizard })),
)

const LICENSE_LABELS: Record<string, string> = {
  L1: '即将到期',
  L2: '宽限中',
  L3: '已到期',
}

interface NavItem {
  value: AppRoute | '/admin/depts'
  label: string
  group: '工作区' | '配置' | '运维' | '平台'
  roles: string[]
}

const DESKTOP_TABS: NavItem[] = [
  { value: '/workspace/phone', label: '话务', group: '工作区', roles: ['agent', 'supervisor', 'org_admin'] },
  { value: '/workspace/collab', label: '协同', group: '工作区', roles: ['agent', 'supervisor', 'org_admin', 'auditor'] },
  { value: '/admin/users', label: '成员', group: '配置', roles: ['org_admin', 'supervisor', 'auditor'] },
  { value: '/admin/depts', label: '部门', group: '配置', roles: ['org_admin', 'supervisor'] },
  { value: '/admin/routes', label: '线路', group: '配置', roles: ['org_admin', 'supervisor'] },
  { value: '/admin/speech', label: '音色', group: '配置', roles: ['org_admin', 'supervisor'] },
  { value: '/admin/schemas', label: '表单', group: '配置', roles: ['org_admin', 'supervisor', 'auditor'] },
  { value: '/admin/calls', label: '外呼', group: '运维', roles: ['org_admin', 'supervisor', 'auditor'] },
  { value: '/admin/diag', label: '自检', group: '运维', roles: ['org_admin', 'super_admin'] },
]

const OPS_TABS: NavItem[] = [
  { value: '/ops/tenants', label: '租户', group: '平台', roles: ['super_admin', 'auditor'] },
  { value: '/ops/trunks', label: '号池', group: '平台', roles: ['super_admin'] },
  { value: '/ops/licenses', label: '授权', group: '平台', roles: ['super_admin'] },
  { value: '/admin/diag', label: '自检', group: '运维', roles: ['super_admin'] },
]

const GROUPS: Array<NavItem['group']> = ['工作区', '配置', '运维', '平台']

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
  const [bootOpen, setBootOpen] = useState(false)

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
      .catch(() => {})
    return () => {
      active = false
    }
  }, [session])

  if (!session) {
    return <main className="min-h-screen bg-[#0a0a0a]">{children}</main>
  }

  const allTabs = session.role === 'super_admin' ? OPS_TABS : [...DESKTOP_TABS, ...OPS_TABS]
  const seen = new Set<string>()
  const visibleTabs = allTabs.filter((tab) => {
    if (seen.has(tab.value)) return false
    if (tab.value === '/workspace/collab' && session.edition === 'cloud' && !session.flagshipCollab) return false
    if (tab.value === '/workspace/phone' && !isDesktopTarget()) return false
    if (!tab.roles.includes(session.role)) return false
    seen.add(tab.value)
    return true
  })

  const activeRoute = visibleTabs.some((t) => t.value === route)
    ? route
    : (visibleTabs[0]?.value ?? route)

  const grouped = GROUPS.map((group) => ({
    group,
    items: visibleTabs.filter((t) => t.group === group),
  })).filter((g) => g.items.length > 0)

  const showLicenseBanner = session.role !== 'agent' && session.licenseLevel !== 'L0'
  const seatLabel =
    seatState === 'active_ready'
      ? '示闲'
      : seatState === 'standby_queued'
        ? '候补'
        : seatState === 'away_locked'
          ? '锁屏'
          : '离线'

  const liveCalls = Object.values(activeCalls)
  const hasCall = liveCalls.length > 0 || callState === 'IN_CALL' || callState === 'RINGING'
  const markStatus: ToneMarkStatus = hasCall
    ? 'active'
    : seatState === 'offline' && !wsConnected
      ? 'offline'
      : 'ready'

  const auraState: ToneAuraState = (() => {
    if (liveCalls.some((c) => c.needs_attention || (c.guard_hits ?? 0) > 0)) return 'attention'
    if (liveCalls.length > 0) {
      let latestCh: 0 | 1 | null = null
      let latestSeq = -1
      for (const call of liveCalls) {
        const items = callUtterances[call.call_id] ?? call.last_utterances ?? []
        const last = items[items.length - 1]
        if (last && last.seq >= latestSeq) {
          latestSeq = last.seq
          latestCh = last.channel
        }
      }
      return latestCh === 0 ? 'speaking' : 'listening'
    }
    if (callState === 'IN_CALL') return 'speaking'
    if (callState === 'RINGING') return 'listening'
    return 'idle'
  })()

  return (
    <div className="flex min-h-screen bg-[#0a0a0a] text-white">
      <ToneAura state={auraState} scope="viewport" liteMode={fallbackActive} />

      <aside className="hidden w-48 shrink-0 flex-col border-r border-white/[0.09] bg-[#0a0a0a] md:flex">
        <div className="flex h-14 shrink-0 items-center gap-2.5 border-b border-[#333333] px-4">
          <ToneMark size={26} status={markStatus} variant="lime-on-dark" />
          <div className="min-w-0 leading-tight">
            <div className="truncate text-xs font-semibold text-white">{session.tenantName}</div>
            <div className="truncate text-[11px] text-[#737373]">
              {session.displayName} · {formatRoleLabel(session.role)}
            </div>
          </div>
        </div>

        <nav aria-label="主工作区导航" className="flex-1 space-y-5 overflow-y-auto px-3 py-4">
          {grouped.map((sec) => (
            <div key={sec.group} className="space-y-0.5">
              <div className="px-2.5 pb-1 text-[11px] text-[#737373]">{sec.group}</div>
              {sec.items.map((tab) => {
                const active = activeRoute === tab.value
                return (
                  <button
                    key={tab.value}
                    type="button"
                    aria-current={active ? 'page' : undefined}
                    onClick={() => navigate(tab.value as AppRoute)}
                    className={`flex w-full items-center gap-2 rounded-[6px] px-2.5 py-1.5 text-left text-xs transition-colors ${
                      active
                        ? 'tab-active'
                        : 'text-white/45 hover:bg-white/[0.04] hover:text-white/85'
                    }`}
                  >
                    <span
                      className={`h-1.5 w-1.5 shrink-0 rounded-full transition-shadow ${
                        active ? 'bg-[#81ff07] shadow-[0_0_8px_rgba(129,255,7,0.75)]' : 'bg-transparent'
                      }`}
                    />
                    <span className="truncate">{tab.label}</span>
                  </button>
                )
              })}
            </div>
          ))}
        </nav>

        <div className="border-t border-white/[0.09] px-4 py-3 text-[11px] text-[#737373]">
          版权所有 浙江星瀚云科技有限公司
        </div>
      </aside>

      <div className="flex min-w-0 flex-1 flex-col">
        {showLicenseBanner && (
          <div
            role="status"
            className="flex items-center justify-center border-b border-black/20 bg-[#fbbf24] px-4 py-1.5 text-xs font-medium text-black"
          >
            授权{LICENSE_LABELS[session.licenseLevel] ?? '提醒'}，剩余 {session.licenseDaysLeft} 天
          </div>
        )}

        {onboardingNeeded && (
          <div
            role="status"
            className="flex items-center justify-between gap-3 border-b border-black/20 bg-[#fbbf24] px-4 py-1.5 text-xs font-medium text-black"
          >
            <span>尚未完成线路或模型开通</span>
            <button
              type="button"
              onClick={() => setOnboardingOpen(true)}
              className="rounded-[4px] bg-[#29200d] px-3 py-1 text-xs font-medium text-[#fff7e6] transition-opacity hover:opacity-90"
            >
              立即开通
            </button>
          </div>
        )}

        <header className="topbar sticky top-0 z-20 flex h-14 shrink-0 items-center justify-between gap-3 px-5">
          <div className="flex min-w-0 items-center gap-2.5">
            <div className="md:hidden">
              <ToneMark size={26} status={markStatus} variant="lime-on-dark" />
            </div>
            <span className="truncate text-sm font-semibold text-white">
              {visibleTabs.find((t) => t.value === activeRoute)?.label ?? 'Tone'}
            </span>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            <GlassBadge tint={0.45}>
              {fallbackActive ? `${seatLabel}·轻量` : seatLabel}
            </GlassBadge>
            <button
              type="button"
              onClick={() => setBootOpen(true)}
              className="rounded-[4px] px-2.5 py-1.5 text-xs text-white/60 transition-colors hover:text-white"
            >
              系统自检
            </button>
            <button
              type="button"
              aria-label="离席锁屏"
              onClick={() => void triggerLock()}
              className="btn-ghost px-3 py-1.5 text-xs"
            >
              锁屏
            </button>
            <button
              type="button"
              onClick={() => void switchShiftLogout()}
              className="rounded-[4px] border border-white/[0.28] px-3 py-1.5 text-xs text-white/80 transition-colors hover:bg-white/[0.08] hover:text-white"
            >
              退出
            </button>
          </div>
        </header>

        <main className="flex-1 overflow-y-auto px-5 py-4">{children}</main>

        <footer className="border-t border-white/[0.09] bg-[#181818] px-4 py-2 text-center text-[11px] text-[#737373] md:hidden">
          版权所有 浙江星瀚云科技有限公司
        </footer>
      </div>

      {bootOpen && (
        <BootScreen liteMode={fallbackActive} onComplete={() => setBootOpen(false)} />
      )}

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
