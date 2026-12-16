import type { ReactNode } from 'react'
import { isDesktopTarget } from '../lib/bridge'
import { useAppStore, type AppRoute } from '../lib/store'
import { useGlassEnv } from './controls-gate'
import { GlassBadge } from './liquid-glass/glass-badge'
import { GlassTabs } from './liquid-glass/glass-tabs'

const DESKTOP_TABS: Array<{ value: AppRoute; label: string; roles: string[] }> = [
  { value: '/workspace/phone', label: '话务工作台', roles: ['agent', 'supervisor', 'org_admin'] },
  { value: '/workspace/collab', label: '多智能体协同', roles: ['agent', 'supervisor', 'org_admin', 'auditor'] },
  { value: '/admin/users', label: '成员与终端', roles: ['org_admin', 'supervisor', 'auditor'] },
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
  const { session, route, navigate, seatState, triggerLock, switchShiftLogout } = useAppStore()
  const { fallbackActive } = useGlassEnv()

  if (!session) {
    return <main className="min-h-screen bg-[#080C14]">{children}</main>
  }

  const allTabs = isDesktopTarget()
    ? DESKTOP_TABS
    : session.role === 'super_admin'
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

  return (
    <div className="flex min-h-screen flex-col bg-[#080C14] text-slate-100">
      {showLicenseBanner && (
        <div
          role="status"
          className="border-b border-amber-500/30 bg-amber-500/15 px-4 py-1.5 text-center text-xs font-medium text-amber-200"
        >
          授权状态 {session.licenseLevel}：距到期或宽限截止剩余 {session.licenseDaysLeft} 天（呼入与红线人工接管永久畅通）
        </div>
      )}

      <header className="flex h-16 shrink-0 items-center justify-between gap-4 border-b border-white/10 bg-[#0b1120] px-4">
        <div className="flex items-center gap-3">
          <div className="flex size-8 items-center justify-center rounded-lg bg-sky-500/20 text-sm font-bold text-sky-300">
            V
          </div>
          <div className="leading-tight">
            <div className="text-xs font-semibold text-white">{session.tenantName}</div>
            <div className="text-[11px] text-slate-400">
              {session.displayName} · {session.role}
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
    </div>
  )
}
