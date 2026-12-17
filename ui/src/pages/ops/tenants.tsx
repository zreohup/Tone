import { Field, FieldLabel } from '@ui-sdk/react/field'
import { lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { formatRoleLabel } from '../../lib/roles'
import { useAppStore } from '../../lib/store'
import type { TenantItem } from '../../lib/types'

const OrgDetailPanel = lazy(() =>
  import('../../ops/org-detail').then((m) => ({ default: m.OrgDetailPanel })),
)
const HostDrawer = lazy(() =>
  import('../../ops/host-drawer').then((m) => ({ default: m.HostDrawer })),
)

interface OpsTenantRow extends TenantItem {
  userCount: number
  activeDeviceCount: number
  routeCount: number
  kbDocCount: number
  inboundCallCount: number
  outboundCallCount: number
  recordCount: number
  openBriefCount: number
  deptCount?: number
  activeQueueCalls?: number
  queueUtilizationPct?: number
  imEscalationCount?: number
  sipMode: 'ops_managed' | 'tenant_self'
  modelMode: 'ops_managed' | 'tenant_self'
  allowGlobalFallback: boolean
  credEpoch: number
  voiceEngineMode?: string
  creditLimitMicros?: number
  monthlyCapMicros?: number
  monthCostMicros?: number
}

function formatRmb(micros: number): string {
  const safe = Number.isFinite(micros) ? micros : 0
  const yuan = safe / 1_000_000
  return `¥${yuan.toLocaleString('zh-CN', { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`
}

function tenantVoiceEngineLabel(raw?: string): string {
  switch ((raw ?? '').trim().toLowerCase()) {
    case 'local_omni_native':
    case 'local_omni':
    case 'native_audio':
      return '全模态直通'
    case 'local_omni_hybrid':
    case 'hybrid_tts':
      return '音色联动'
    case 'local_cascade':
    case 'cascade':
      return '级联保底'
    case 'cloud_realtime':
    case 'cloud_rt':
      return '云端实时'
    default:
      return ''
  }
}

interface OpsReviewItem {
  id: string
  tenant_id: string
  tenant_name?: string
  schema_id?: string
  name?: string
  kind?: string
  status?: string
  submitted_at?: string
  diff?: Array<{ field: string; before?: string; after?: string }>
  before_text?: string
  after_text?: string
}

interface OpsAuditRow {
  id: string
  tenant_id?: string
  tenant_name?: string
  actor?: string
  role?: string
  action?: string
  target?: string
  summary?: string
  created_at?: string
}

function optNum(val: unknown): number | undefined {
  if (val === undefined || val === null || val === '') return undefined
  const n = Number(val)
  return Number.isFinite(n) ? n : undefined
}

function normalizeTenantRow(raw: Record<string, unknown>): OpsTenantRow {
  const sipMode = raw.sip_mode === 'ops_managed' ? 'ops_managed' : 'tenant_self'
  const modelMode = raw.model_mode === 'ops_managed' ? 'ops_managed' : 'tenant_self'
  const deptCount = optNum(raw.dept_count ?? raw.dept_cnt)
  const activeQueueCalls = optNum(raw.active_queue_calls ?? raw.live_call_count ?? raw.queue_active)
  const queueUtilizationPct = optNum(raw.queue_utilization_pct ?? raw.queue_util_pct)
  const imEscalationCount = optNum(raw.im_escalation_count ?? raw.im_escalations ?? raw.escalation_count)
  const rawEngineMode = raw.voice_engine_mode ?? raw.engine_mode ?? raw.speech_mode ?? raw.voice_mode
  const voiceEngineMode = typeof rawEngineMode === 'string' && rawEngineMode.trim() ? rawEngineMode.trim() : undefined
  const creditLimitMicros = optNum(raw.credit_limit_micros ?? raw.creditLimitMicros)
  const monthlyCapMicros = optNum(raw.monthly_cap_micros ?? raw.monthlyCapMicros)
  const monthCostMicros = optNum(raw.month_cost_micros ?? raw.monthly_cost_micros ?? raw.cost_micros)
  return {
    id: String(raw.tenant_id ?? raw.id ?? ''),
    name: String(raw.name ?? ''),
    shortCode: String(raw.code ?? raw.shortCode ?? ''),
    pack: String(raw.pack ?? 'default'),
    tier: (raw.tier === 'standard' ? 'standard' : 'flagship') as 'flagship' | 'standard',
    status: (raw.status === 'suspended' ? 'suspended' : 'active') as 'active' | 'suspended',
    maxDevices: Number(raw.max_devices ?? raw.maxDevices ?? 40),
    vdiSlots: Number(raw.vdi_slots ?? raw.vdiSlots ?? 0),
    maxSeats: Number(raw.max_seats ?? raw.maxSeats ?? 20),
    maxLines: Number(raw.max_lines ?? raw.maxLines ?? 30),
    cpsLimit: Number(raw.cps_limit ?? raw.cpsLimit ?? 10),
    balanceMicros: Number(raw.balance_micros ?? raw.balanceMicros ?? 0),
    frozenMicros: Number(raw.frozen_micros ?? raw.frozenMicros ?? 0),
    autoLimitOnExpiry: Boolean(raw.auto_limit_on_expiry ?? raw.autoLimitOnExpiry ?? true),
    certExpiresAt: String(raw.cert_expires_at ?? raw.certExpiresAt ?? '—'),
    userCount: Number(raw.user_count ?? raw.user_cnt ?? 0),
    activeDeviceCount: Number(raw.active_device_count ?? raw.device_cnt ?? 0),
    routeCount: Number(raw.route_count ?? raw.route_cnt ?? 0),
    kbDocCount: Number(raw.kb_doc_count ?? raw.kb_doc_cnt ?? 0),
    inboundCallCount: Number(raw.inbound_call_count ?? raw.inbound_cnt ?? 0),
    outboundCallCount: Number(raw.outbound_call_count ?? raw.outbound_cnt ?? 0),
    recordCount: Number(raw.record_count ?? raw.record_cnt ?? 0),
    openBriefCount: Number(raw.open_brief_count ?? raw.open_brief_cnt ?? 0),
    deptCount,
    activeQueueCalls,
    queueUtilizationPct,
    imEscalationCount,
    sipMode,
    modelMode,
    allowGlobalFallback: raw.allow_global_fallback === undefined ? true : Boolean(raw.allow_global_fallback),
    credEpoch: Number(raw.cred_epoch ?? 1),
    voiceEngineMode,
    creditLimitMicros,
    monthlyCapMicros,
    monthCostMicros,
  }
}

export function TenantsPage() {
  const { session, openModal, notify } = useAppStore()
  const isOnprem = session?.edition === 'onprem'

  const [tenants, setTenants] = useState<OpsTenantRow[]>([])
  const [subView, setSubView] = useState<'ledger' | 'drilldown' | 'reviews' | 'audits'>('ledger')
  const [query, setQuery] = useState('')
  const [tierFilter, setTierFilter] = useState('all')
  const [selectedId, setSelectedId] = useState('')
  const [topupCny, setTopupCny] = useState('1000')
  const [quotaDevices, setQuotaDevices] = useState('40')
  const [quotaSeats, setQuotaSeats] = useState('20')
  const [quotaLines, setQuotaLines] = useState('30')
  const [autoLimit, setAutoLimit] = useState(true)
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [hostDrawerOpen, setHostDrawerOpen] = useState(false)

  // Reviews state
  const [reviews, setReviews] = useState<OpsReviewItem[]>([])
  const [reviewsLoading, setReviewsLoading] = useState(false)
  const [reviewsErr, setReviewsErr] = useState('')
  const [selectedReviewId, setSelectedReviewId] = useState('')
  const [rejectReason, setRejectReason] = useState('')

  // Audits state
  const [audits, setAudits] = useState<OpsAuditRow[]>([])
  const [auditsLoading, setAuditsLoading] = useState(false)
  const [auditsErr, setAuditsErr] = useState('')
  const [drillOpsStats, setDrillOpsStats] = useState<{
    deptCount?: number
    queueUtilizationPct?: number
    activeQueueCalls?: number
    imEscalationCount?: number
    voiceEngineMode?: string
    creditLimitMicros?: number
    monthlyCapMicros?: number
    monthCostMicros?: number
  } | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const loadTenants = useCallback(async () => {
    setLoading(true)
    setLoadError('')
    try {
      const res = await apiFetch<{
        items?: Array<Record<string, unknown>>
        tenants?: Array<Record<string, unknown>>
      }>('GET', '/api/v1/ops/tenants', undefined, true)
      if (!mountedRef.current) return
      const list = (res.tenants ?? res.items ?? []).map(normalizeTenantRow)
      setTenants(list)
      if (list.length > 0) {
        setSelectedId((prev) => prev || list[0].id)
      }
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '组织列表加载失败，请稍后重试'))
      }
    } finally {
      if (mountedRef.current) setLoading(false)
    }
  }, [])

  const loadReviews = useCallback(async () => {
    setReviewsLoading(true)
    setReviewsErr('')
    try {
      const res = await apiFetch<{ items?: OpsReviewItem[]; reviews?: OpsReviewItem[] }>(
        'GET',
        '/api/v1/ops/reviews',
        undefined,
        true,
      )
      if (!mountedRef.current) return
      const list = res.items ?? res.reviews ?? []
      setReviews(list)
      if (list.length > 0) {
        setSelectedReviewId((prev) => (list.some((r) => r.id === prev) ? prev : list[0].id))
      } else {
        setSelectedReviewId('')
      }
    } catch (err) {
      if (mountedRef.current) {
        setReviewsErr(formatUserError(err, '待审话术队列加载失败'))
      }
    } finally {
      if (mountedRef.current) setReviewsLoading(false)
    }
  }, [])

  const loadAudits = useCallback(async () => {
    setAuditsLoading(true)
    setAuditsErr('')
    try {
      const res = await apiFetch<{ items?: OpsAuditRow[]; audits?: OpsAuditRow[] }>(
        'GET',
        '/api/v1/ops/audits',
        undefined,
        true,
      )
      if (!mountedRef.current) return
      setAudits(res.items ?? res.audits ?? [])
    } catch (err) {
      if (mountedRef.current) {
        setAuditsErr(formatUserError(err, '跨租户脱敏审计记录加载失败'))
      }
    } finally {
      if (mountedRef.current) setAuditsLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadTenants()
  }, [loadTenants])

  useEffect(() => {
    if (subView === 'reviews') void loadReviews()
    if (subView === 'audits') void loadAudits()
  }, [subView, loadReviews, loadAudits])

  useEffect(() => {
    if (subView !== 'drilldown' || !selectedId) {
      setDrillOpsStats(null)
      return
    }
    let active = true
    void apiFetch<Record<string, unknown>>(
      'GET',
      `/api/v1/ops/tenants/${encodeURIComponent(selectedId)}/overview`,
      undefined,
      true,
    )
      .then((ov) => {
        if (!active || !ov) return
        const deptCount = optNum(ov.dept_count ?? ov.dept_cnt)
        const activeQueueCalls = optNum(ov.active_queue_calls ?? ov.live_call_count ?? ov.queue_active)
        const queueUtilizationPct = optNum(ov.queue_utilization_pct ?? ov.queue_util_pct)
        const imEscalationCount = optNum(ov.im_escalation_count ?? ov.im_escalations ?? ov.escalation_count)
        const rawMode = ov.voice_engine_mode ?? ov.engine_mode ?? ov.speech_mode ?? ov.voice_mode
        const voiceEngineMode = typeof rawMode === 'string' && rawMode.trim() ? rawMode.trim() : undefined
        const creditLimitMicros = optNum(ov.credit_limit_micros ?? ov.creditLimitMicros)
        const monthlyCapMicros = optNum(ov.monthly_cap_micros ?? ov.monthlyCapMicros)
        const monthCostMicros = optNum(ov.month_cost_micros ?? ov.monthly_cost_micros ?? ov.cost_micros)
        if (
          deptCount !== undefined ||
          activeQueueCalls !== undefined ||
          queueUtilizationPct !== undefined ||
          imEscalationCount !== undefined ||
          voiceEngineMode !== undefined ||
          creditLimitMicros !== undefined ||
          monthlyCapMicros !== undefined ||
          monthCostMicros !== undefined
        ) {
          setDrillOpsStats({
            deptCount,
            activeQueueCalls,
            queueUtilizationPct,
            imEscalationCount,
            voiceEngineMode,
            creditLimitMicros,
            monthlyCapMicros,
            monthCostMicros,
          })
        } else {
          setDrillOpsStats(null)
        }
      })
      .catch(() => {
        if (active) setDrillOpsStats(null)
      })
    return () => {
      active = false
    }
  }, [subView, selectedId])

  const filtered = useMemo(() => {
    return tenants.filter(
      (t) =>
        (tierFilter === 'all' || t.tier === tierFilter) &&
        (!query || t.name.includes(query) || t.shortCode.includes(query)),
    )
  }, [tenants, tierFilter, query])

  const selected = tenants.find((t) => t.id === selectedId) ?? tenants[0]
  const selectedReview = reviews.find((r) => r.id === selectedReviewId) ?? reviews[0]

  useEffect(() => {
    if (!selected) return
    setQuotaDevices(String(selected.maxDevices))
    setQuotaSeats(String(selected.maxSeats))
    setQuotaLines(String(selected.maxLines))
    setAutoLimit(selected.autoLimitOnExpiry)
  }, [selected?.id, selected?.maxDevices, selected?.maxSeats, selected?.maxLines, selected?.autoLimitOnExpiry])

  const createTenant = async () => {
    const code = `VX${1000 + tenants.length}`
    const name = `${isOnprem ? '内网分支机构' : '新签约企业'}-${tenants.length + 1}`
    try {
      const res = await apiFetch<{ tenant_id?: string; code?: string }>(
        'POST',
        '/api/v1/ops/tenants',
        {
          code,
          name,
          edition: isOnprem ? 'onprem' : 'cloud',
          tier: 'flagship',
          balance_micros: isOnprem ? 0 : 10_000_000,
          admin_login: `admin_${code.toLowerCase()}`,
          admin_name: `${name}管理员`,
        },
        true,
      )
      await loadTenants()
      if (res.tenant_id) setSelectedId(res.tenant_id)
      notify('组织已开通', `已初始化租户空间（${res.code || code}）`, 'success')
    } catch (err) {
      notify('组织开通失败', formatUserError(err, '无法创建新组织，请核对参数后重试'), 'error')
    }
  }

  const saveQuota = async () => {
    if (!selected) return
    try {
      await apiFetch(
        'PATCH',
        `/api/v1/ops/tenants/${encodeURIComponent(selected.id)}`,
        {
          max_devices: Math.max(1, Number(quotaDevices) || selected.maxDevices),
          max_seats: Math.max(1, Number(quotaSeats) || selected.maxSeats),
          max_lines: Math.max(1, Number(quotaLines) || selected.maxLines),
          auto_limit_on_expiry: autoLimit,
        },
        true,
      )
      setTenants((prev) =>
        prev.map((x) =>
          x.id === selected.id
            ? {
                ...x,
                maxDevices: Math.max(1, Number(quotaDevices) || x.maxDevices),
                maxSeats: Math.max(1, Number(quotaSeats) || x.maxSeats),
                maxLines: Math.max(1, Number(quotaLines) || x.maxLines),
                autoLimitOnExpiry: autoLimit,
              }
            : x,
        ),
      )
      notify('组织配额已更新', `${selected.name} 的席位与终端配额已生效`, 'success')
    } catch (err) {
      notify('配额更新失败', formatUserError(err, '更新组织配额失败，请稍后重试'), 'error')
    }
  }

  const handleApproveReview = async (review: OpsReviewItem) => {
    try {
      await apiFetch(
        'POST',
        `/api/v1/ops/reviews/${encodeURIComponent(review.id)}/approve`,
        {},
        true,
      )
      notify('合规双审通过', `已批准「${review.name || review.id}」并立即生效`, 'success')
      await loadReviews()
    } catch (err) {
      notify('审批通过失败', formatUserError(err, '无法批准该审核单，请稍后重试'), 'error')
    }
  }

  const handleRejectReview = async (review: OpsReviewItem) => {
    if (!rejectReason.trim()) {
      notify('请填写驳回理由', '驳回话术或表单变更必须填写明确的整改说明', 'error')
      return
    }
    try {
      await apiFetch(
        'POST',
        `/api/v1/ops/reviews/${encodeURIComponent(review.id)}/reject`,
        { reason: rejectReason.trim() },
        true,
      )
      setRejectReason('')
      notify('已驳回变更申请', '已退回所属机构管理员修改', 'info')
      await loadReviews()
    } catch (err) {
      notify('驳回操作失败', formatUserError(err, '无法提交驳回操作，请稍后重试'), 'error')
    }
  }

  return (
    <div data-testid="page-p5-1" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">
            {isOnprem ? '集团多分支总控台' : '多租户账本与合规总控'}
          </h1>
          <div className="flex gap-1.5 text-xs">
            {(
              [
                ['ledger', isOnprem ? '分支机构与配额' : '开户与资金账本'],
                ['drilldown', '单组织穿透巡检'],
                ['reviews', '公网话术双审'],
                ['audits', '跨租户脱敏审计'],
              ] as const
            ).map(([k, lbl]) => (
              <button
                key={k}
                type="button"
                onClick={() => setSubView(k)}
                className={`rounded-full px-3 py-1 ${
                  subView === k ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.05] text-[#c4c4c4]'
                }`}
              >
                {lbl}
              </button>
            ))}
          </div>
        </div>

        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索企业名称或机构短码"
            hintText="检索企业名称或机构短码"
            onQueryChange={setQuery}
            layers={[
              {
                value: 'tenants',
                label: '租户',
                icon: <span className="text-xs">@</span>,
                items: tenants.map((t) => ({ value: t.id, label: `${t.name} (${t.shortCode})` })),
              },
            ]}
            onAction={(item) => setSelectedId(item.value)}
            className="w-64"
          />

          <GlassSelect
            label="版本筛选"
            value={tierFilter}
            onValueChange={(v) => setTierFilter(v ?? 'all')}
            options={[
              { value: 'all', label: '全部版本' },
              { value: 'flagship', label: '协同旗舰版' },
              { value: 'standard', label: '标准版' },
            ]}
            className="w-40"
          />

          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-[#81ff07] font-semibold text-black"
            pendingLabel="开户中"
            successLabel="已开户"
            resetAfter={1000}
            onAction={createTenant}
          >
            {isOnprem ? '新建分支机构' : '新建企业租户'}
          </GlassActionButton>
        </div>
      </div>

      {subView === 'ledger' && (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-8 overflow-hidden rounded-2xl border border-white/[0.09] bg-[#171717]">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                <tr className="h-9">
                  <th className="px-3">组织名称</th>
                  <th className="px-3">短码</th>
                  <th className="px-3">终端与席位配额</th>
                  <th className="px-3">托管锁</th>
                  {!isOnprem ? (
                    <>
                      <th className="px-3">可用余额</th>
                      <th className="px-3">冻结金额</th>
                    </>
                  ) : (
                    <>
                      <th className="px-3">成员与终端</th>
                      <th className="px-3">通话与线索</th>
                    </>
                  )}
                  <th className="px-3">状态</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {filtered.length === 0 ? (
                  <tr>
                    <td colSpan={7} className="px-3 py-8 text-center text-[#9b9b9b]">
                      {loading ? '正在加载组织台账...' : loadError || '暂无组织记录'}
                    </td>
                  </tr>
                ) : (
                  filtered.map((t) => (
                    <tr
                      key={t.id}
                      onClick={() => setSelectedId(t.id)}
                      className={`h-9 cursor-pointer ${
                        selected?.id === t.id ? 'bg-[#81ff07]/10' : 'hover:bg-white/[0.03]'
                      }`}
                    >
                      <td className="px-3 text-white">{t.name}</td>
                      <td className="px-3 font-mono text-[#81ff07]">{t.shortCode || '—'}</td>
                      <td className="px-3 tabular-nums text-[#c4c4c4]">
                        终端 {t.maxDevices} · 席位 {t.maxSeats}
                      </td>
                      <td className="px-3 text-[11px] text-[#c4c4c4]">
                        <div>
                          {t.sipMode === 'ops_managed' ? '线路托管' : '线路自管'} ·{' '}
                          {t.modelMode === 'ops_managed' ? '模型托管' : '模型自管'}
                        </div>
                        {tenantVoiceEngineLabel(t.voiceEngineMode) && (
                          <span className="mt-0.5 inline-block rounded-full border border-emerald-400/35 bg-emerald-500/15 px-1.5 py-0.5 text-[10px] font-medium text-emerald-200">
                            {tenantVoiceEngineLabel(t.voiceEngineMode)}
                          </span>
                        )}
                      </td>
                      {!isOnprem ? (
                        <>
                          <td className="px-3 tabular-nums font-mono text-emerald-300">{formatRmb(t.balanceMicros)}</td>
                          <td className="px-3 tabular-nums font-mono text-amber-300">{formatRmb(t.frozenMicros)}</td>
                        </>
                      ) : (
                        <>
                          <td className="px-3 tabular-nums text-[#c4c4c4]">
                            成员 {t.userCount} · 终端 {t.activeDeviceCount}
                          </td>
                          <td className="px-3 tabular-nums text-emerald-200">
                            通话 {t.inboundCallCount + t.outboundCallCount} · 线索 {t.recordCount}
                          </td>
                        </>
                      )}
                      <td className="px-3">
                        <span className={t.status === 'active' ? 'text-emerald-300' : 'text-rose-300'}>
                          {t.status === 'active' ? '正常启用' : '已封停'}
                        </span>
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </section>

          <aside className="col-span-4 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
            <h2 className="font-semibold text-white">
              {isOnprem ? '分支配额调整与托管控制' : '配额调整、托管配置与应急封停'}
            </h2>
            {selected ? (
              <>
                <div className="rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 px-3 py-2 text-[11px] text-[#c4c4c4]">
                  <div>
                    当前选中：<span className="font-semibold text-white">{selected.name}</span>（路由 {selected.routeCount} · 知识库{' '}
                    {selected.kbDocCount} · 待跟进 {selected.openBriefCount}
                    {selected.deptCount !== undefined ? ` · 部门 ${selected.deptCount}` : ''}
                    {selected.imEscalationCount !== undefined ? ` · 人工介入推送 ${selected.imEscalationCount}` : ''}）
                  </div>
                  {(tenantVoiceEngineLabel(selected.voiceEngineMode) ||
                    (!isOnprem &&
                      (selected.creditLimitMicros !== undefined ||
                        selected.monthlyCapMicros !== undefined ||
                        selected.monthCostMicros !== undefined))) && (
                    <div className="mt-1.5 flex flex-wrap items-center gap-2 text-[11px]">
                      {tenantVoiceEngineLabel(selected.voiceEngineMode) && (
                        <span className="rounded-full border border-emerald-400/35 bg-emerald-500/15 px-2 py-0.5 text-[10px] font-medium text-emerald-200">
                          语音引擎：{tenantVoiceEngineLabel(selected.voiceEngineMode)}
                        </span>
                      )}
                      {!isOnprem && selected.creditLimitMicros !== undefined && (
                        <span className="font-mono tabular-nums text-[#c4c4c4]">
                          信用额度 {formatRmb(selected.creditLimitMicros)}
                        </span>
                      )}
                      {!isOnprem && selected.monthlyCapMicros !== undefined && (
                        <span className="font-mono tabular-nums text-amber-200">
                          月度封顶 {formatRmb(selected.monthlyCapMicros)}
                        </span>
                      )}
                      {!isOnprem && selected.monthCostMicros !== undefined && (
                        <span className="font-mono tabular-nums text-white/85">
                          本月消耗 {formatRmb(selected.monthCostMicros)}
                        </span>
                      )}
                    </div>
                  )}
                </div>

                <div className="grid grid-cols-3 gap-2">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">设备上限</FieldLabel>
                    <input
                      aria-label="设备上限"
                      type="number"
                      value={quotaDevices}
                      onChange={(e) => setQuotaDevices(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 tabular-nums text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">席位上限</FieldLabel>
                    <input
                      aria-label="席位上限"
                      type="number"
                      value={quotaSeats}
                      onChange={(e) => setQuotaSeats(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 tabular-nums text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">线路并发</FieldLabel>
                    <input
                      aria-label="线路并发"
                      type="number"
                      value={quotaLines}
                      onChange={(e) => setQuotaLines(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 tabular-nums text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                </div>

                <div className="flex flex-wrap gap-2">
                  <button
                    type="button"
                    onClick={() => void saveQuota()}
                    className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-1.5 font-medium text-[#c4c4c4] hover:brightness-105/25"
                  >
                    保存配额
                  </button>
                  <button
                    type="button"
                    onClick={() => setHostDrawerOpen(true)}
                    className="rounded-lg border border-indigo-400/40 bg-indigo-500/15 px-3 py-1.5 font-medium text-indigo-200 hover:brightness-105/25"
                  >
                    线路与模型托管
                  </button>
                  <button
                    type="button"
                    onClick={() => setSubView('drilldown')}
                    className="rounded-lg border border-white/[0.16] bg-white/[0.06] px-3 py-1.5 text-white/85 hover:bg-white/[0.12]"
                  >
                    穿透查看业务
                  </button>
                </div>

                {!isOnprem && (
                  <Field className="flex flex-col gap-1 border-t border-white/[0.09] pt-2">
                    <FieldLabel className="text-[#c4c4c4]">充值金额（元）</FieldLabel>
                    <input
                      aria-label="充值金额"
                      type="number"
                      value={topupCny}
                      onChange={(e) => setTopupCny(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                )}

                <SwitchField
                  label="资质到期自动冻结主动外呼"
                  checked={autoLimit}
                  onCheckedChange={setAutoLimit}
                />

                <div className="flex gap-2 pt-1">
                  {!isOnprem && (
                    <button
                      type="button"
                      onClick={async () => {
                        const addMicros = Math.max(0, Number(topupCny) || 0) * 1_000_000
                        try {
                          await apiFetch(
                            'POST',
                            `/api/v1/ops/tenants/${encodeURIComponent(selected.id)}/topup`,
                            { add_micros: addMicros },
                            true,
                          )
                          setTenants((prev) =>
                            prev.map((x) =>
                              x.id === selected.id ? { ...x, balanceMicros: x.balanceMicros + addMicros } : x,
                            ),
                          )
                          notify('充值入账成功', `新增 ${formatRmb(addMicros)}`, 'success')
                        } catch (err) {
                          notify('充值失败', formatUserError(err, '充值未能入账，请稍后重试'), 'error')
                        }
                      }}
                      className="rounded-lg bg-emerald-600 px-3 py-1.5 font-medium text-white"
                    >
                      确认充值
                    </button>
                  )}

                  <button
                    type="button"
                    onClick={() =>
                      openModal({
                        kind: 'confirm_slide',
                        title: `紧急封停租户 ${selected.name}`,
                        description: '滑动确认后立即断开在途通话、注销语音线路并暂停协同工作区。',
                        confirmLabel: '向右滑动确认紧急封停',
                        danger: true,
                        onConfirm: async () => {
                          try {
                            await apiFetch(
                              'POST',
                              `/api/v1/ops/tenants/${encodeURIComponent(selected.id)}/suspend`,
                              { reason: 'fraud_kill_switch' },
                              true,
                            )
                            setTenants((prev) =>
                              prev.map((x) => (x.id === selected.id ? { ...x, status: 'suspended' } : x)),
                            )
                            notify('租户已封停', '在途通话与在线席位已清空', 'success')
                          } catch (err) {
                            notify('封停执行失败', formatUserError(err, '无法执行封停操作'), 'error')
                            throw err
                          }
                        },
                      })
                    }
                    className="rounded-lg bg-rose-600 px-3 py-1.5 font-medium text-white"
                  >
                    紧急封停租户
                  </button>
                </div>
              </>
            ) : (
              <div className="rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-3 text-[#9b9b9b]">
                选中左侧组织后可执行配额调整、托管配置或穿透巡检
              </div>
            )}
          </aside>
        </div>
      )}

      {subView === 'drilldown' && selected && (
        <div className="space-y-3">
          {(() => {
            const deptCount = drillOpsStats?.deptCount ?? selected.deptCount
            const activeCalls = drillOpsStats?.activeQueueCalls ?? selected.activeQueueCalls
            const utilPct =
              drillOpsStats?.queueUtilizationPct ??
              selected.queueUtilizationPct ??
              (activeCalls !== undefined && selected.maxLines > 0
                ? Math.min(100, Math.round((activeCalls / selected.maxLines) * 100))
                : undefined)
            const imEsc = drillOpsStats?.imEscalationCount ?? selected.imEscalationCount
            const engineLabel = tenantVoiceEngineLabel(drillOpsStats?.voiceEngineMode ?? selected.voiceEngineMode)
            const creditLimit = drillOpsStats?.creditLimitMicros ?? selected.creditLimitMicros
            const monthlyCap = drillOpsStats?.monthlyCapMicros ?? selected.monthlyCapMicros
            const monthCost = drillOpsStats?.monthCostMicros ?? selected.monthCostMicros
            if (
              deptCount === undefined &&
              utilPct === undefined &&
              imEsc === undefined &&
              !engineLabel &&
              creditLimit === undefined &&
              monthlyCap === undefined &&
              monthCost === undefined
            ) {
              return null
            }
            return (
              <div
                data-testid="ops-tenant-dept-summary"
                className="grid grid-cols-1 gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs sm:grid-cols-2 lg:grid-cols-4"
              >
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 py-2.5">
                  <div className="text-[#9b9b9b]">部门建制数</div>
                  <div className="mt-1 text-base font-semibold tabular-nums text-white">
                    {deptCount !== undefined ? `${deptCount} 个` : '—'}
                  </div>
                </div>
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 py-2.5">
                  <div className="text-[#9b9b9b]">实时队列并发利用率</div>
                  <div className="mt-1 text-base font-semibold tabular-nums text-[#81ff07]">
                    {utilPct !== undefined ? `${utilPct}%` : '—'}
                    {activeCalls !== undefined ? (
                      <span className="ml-2 text-xs font-normal text-[#9b9b9b]">
                        在途 {activeCalls} 路
                      </span>
                    ) : null}
                  </div>
                </div>
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 py-2.5">
                  <div className="text-[#9b9b9b]">外部即时消息介入次数</div>
                  <div className="mt-1 text-base font-semibold tabular-nums text-amber-300">
                    {imEsc !== undefined ? `${imEsc} 次` : '—'}
                  </div>
                </div>
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 py-2.5">
                  <div className="text-[#9b9b9b]">生效语音引擎</div>
                  <div className="mt-1 text-base font-semibold text-emerald-300">
                    {engineLabel || '—'}
                  </div>
                  {!isOnprem && (creditLimit !== undefined || monthlyCap !== undefined || monthCost !== undefined) && (
                    <div className="mt-1 font-mono text-[11px] tabular-nums text-[#9b9b9b]">
                      {monthCost !== undefined ? `本月 ${formatRmb(monthCost)}` : ''}
                      {monthlyCap !== undefined ? ` · 封顶 ${formatRmb(monthlyCap)}` : ''}
                      {creditLimit !== undefined ? ` · 额度 ${formatRmb(creditLimit)}` : ''}
                    </div>
                  )}
                </div>
              </div>
            )
          })()}
          <Suspense
            fallback={
              <div className="rounded-2xl border border-white/[0.09] bg-[#171717] p-6 text-center text-xs text-[#9b9b9b]">
                正在加载组织结构化穿透视图...
              </div>
            }
          >
            <OrgDetailPanel
              tenantId={selected.id}
              tenantName={selected.name}
              tenantCode={selected.shortCode}
              sipMode={selected.sipMode}
              modelMode={selected.modelMode}
              allowGlobalFallback={selected.allowGlobalFallback}
            />
          </Suspense>
        </div>
      )}

      {subView === 'reviews' && (
        <section className="grid grid-cols-12 gap-4 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
          <div className="col-span-4 space-y-2 border-r border-white/[0.09] pr-3">
            <div className="flex items-center justify-between">
              <span className="font-semibold text-white">跨租户待审队列（{reviews.length}）</span>
              <button
                type="button"
                onClick={() => void loadReviews()}
                className="text-[11px] text-[#81ff07] hover:underline"
              >
                刷新
              </button>
            </div>
            {reviewsErr ? (
              <div className="rounded-lg border border-rose-500/30 bg-rose-500/10 p-2.5 text-rose-200">{reviewsErr}</div>
            ) : reviewsLoading ? (
              <div className="p-3 text-[#9b9b9b]">正在加载待审记录...</div>
            ) : reviews.length === 0 ? (
              <div className="rounded-lg border border-white/[0.09] bg-[#0a0a0a]/50 p-3 text-[#9b9b9b]">
                当前无待审话术或表单变更
              </div>
            ) : (
              reviews.map((r) => (
                <button
                  key={r.id}
                  type="button"
                  onClick={() => setSelectedReviewId(r.id)}
                  className={`w-full rounded-xl border p-3 text-left ${
                    selectedReview?.id === r.id
                      ? 'border-sky-400 bg-[#81ff07]/10 text-black font-semibold'
                      : 'border-white/[0.09] bg-[#0a0a0a]/50 text-[#c4c4c4] hover:bg-white/[0.04]'
                  }`}
                >
                  <div className="font-medium text-white">{r.name || '话术与表单变更申请'}</div>
                  <div className="mt-0.5 text-[11px] text-[#9b9b9b]">
                    {r.tenant_name || r.tenant_id} · {r.submitted_at || '待审'}
                  </div>
                </button>
              ))
            )}
          </div>

          <div className="col-span-8 flex flex-col justify-between space-y-4">
            {selectedReview ? (
              <>
                <div className="space-y-3">
                  <div className="font-semibold text-white">
                    变更内容结构化差异比对：{selectedReview.name || selectedReview.id}
                  </div>

                  {Array.isArray(selectedReview.diff) && selectedReview.diff.length > 0 ? (
                    <div className="overflow-hidden rounded-xl border border-white/[0.09]">
                      <table className="w-full text-left">
                        <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                          <tr className="h-8">
                            <th className="px-3">变更字段</th>
                            <th className="px-3">修改前</th>
                            <th className="px-3">修改后</th>
                          </tr>
                        </thead>
                        <tbody className="divide-y divide-white/5">
                          {selectedReview.diff.map((d) => (
                            <tr key={d.field} className="align-top">
                              <td className="px-3 py-2 font-medium text-white/85">{d.field}</td>
                              <td className="px-3 py-2 text-rose-200/80">{d.before || '—'}</td>
                              <td className="px-3 py-2 text-emerald-200">{d.after || '—'}</td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  ) : (
                    <div className="grid grid-cols-2 gap-3">
                      <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
                        <div className="mb-1 text-[#9b9b9b]">变更前内容</div>
                        <div className="whitespace-pre-wrap text-[#c4c4c4]">{selectedReview.before_text || '首次提交'}</div>
                      </div>
                      <div className="rounded-xl border border-emerald-400/25 bg-emerald-500/5 p-3">
                        <div className="mb-1 text-emerald-300">变更后内容</div>
                        <div className="whitespace-pre-wrap text-emerald-100">{selectedReview.after_text || '—'}</div>
                      </div>
                    </div>
                  )}
                </div>

                <div className="space-y-2 border-t border-white/[0.09] pt-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">驳回整改理由（点击驳回时必填）</FieldLabel>
                    <input
                      aria-label="驳回整改理由"
                      value={rejectReason}
                      onChange={(e) => setRejectReason(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <div className="flex justify-end gap-2">
                    <button
                      type="button"
                      onClick={() => void handleRejectReview(selectedReview)}
                      className="rounded-lg border border-rose-400/40 bg-rose-500/15 px-3.5 py-1.5 text-rose-200 hover:bg-rose-500/25"
                    >
                      驳回并退回修改
                    </button>
                    <button
                      type="button"
                      onClick={() => void handleApproveReview(selectedReview)}
                      className="rounded-lg bg-emerald-600 px-3.5 py-1.5 font-medium text-white hover:bg-emerald-500"
                    >
                      批准并签发准入
                    </button>
                  </div>
                </div>
              </>
            ) : (
              <div className="rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-6 text-center text-[#9b9b9b]">
                请选择左侧待审申请查看字段差异
              </div>
            )}
          </div>
        </section>
      )}

      {subView === 'audits' && (
        <section className="space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs text-[#c4c4c4]">
          <div className="flex items-center justify-between">
            <div>
              <div className="font-semibold text-white">跨租户脱敏审计记录</div>
              <div className="text-[11px] text-[#9b9b9b]">
                默认仅展示脱敏操作摘要；如需调阅指定录音或客户明细，须先校验所属机构管理员签发的 4 小时排障授权码。
              </div>
            </div>
            <button
              type="button"
              onClick={() => void loadAudits()}
              className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-3 py-1.5 text-white/85 hover:bg-white/[0.1]"
            >
              刷新审计流
            </button>
          </div>

          {auditsErr ? (
            <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-rose-200">{auditsErr}</div>
          ) : (
            <div className="overflow-x-auto rounded-xl border border-white/[0.09]">
              <table className="w-full text-left">
                <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                  <tr className="h-9">
                    <th className="px-3">时间</th>
                    <th className="px-3">所属组织</th>
                    <th className="px-3">操作人</th>
                    <th className="px-3">职务</th>
                    <th className="px-3">操作类型</th>
                    <th className="px-3">脱敏摘要</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-white/5">
                  {auditsLoading ? (
                    <tr>
                      <td colSpan={6} className="px-3 py-6 text-center text-[#9b9b9b]">
                        正在加载脱敏审计记录...
                      </td>
                    </tr>
                  ) : audits.length === 0 ? (
                    <tr>
                      <td colSpan={6} className="px-3 py-6 text-center text-[#9b9b9b]">
                        暂无跨租户审计记录
                      </td>
                    </tr>
                  ) : (
                    audits.map((a) => (
                      <tr key={a.id} className="h-9 hover:bg-white/[0.02]">
                        <td className="px-3 font-mono text-[#9b9b9b]">{a.created_at || '—'}</td>
                        <td className="px-3 text-white/85">{a.tenant_name || a.tenant_id || '—'}</td>
                        <td className="px-3 text-white">{a.actor || '—'}</td>
                        <td className="px-3 text-[#c4c4c4]">{formatRoleLabel(a.role)}</td>
                        <td className="px-3 font-mono text-[#c4c4c4]">{a.action || '—'}</td>
                        <td className="px-3 text-[#c4c4c4]">{a.summary || a.target || '—'}</td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>
          )}
        </section>
      )}

      {hostDrawerOpen && selected && (
        <Suspense fallback={null}>
          <HostDrawer
            tenantId={selected.id}
            tenantName={selected.name}
            sipMode={selected.sipMode}
            modelMode={selected.modelMode}
            allowGlobalFallback={selected.allowGlobalFallback}
            onClose={() => setHostDrawerOpen(false)}
            onUpdated={(next) => {
              setTenants((prev) =>
                prev.map((x) =>
                  x.id === selected.id
                    ? {
                        ...x,
                        sipMode: next.sipMode,
                        modelMode: next.modelMode,
                        allowGlobalFallback: next.allowGlobalFallback,
                      }
                    : x,
                ),
              )
            }}
          />
        </Suspense>
      )}
    </div>
  )
}
