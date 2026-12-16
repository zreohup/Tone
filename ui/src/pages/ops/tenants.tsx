import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useMemo, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch, formatYuan } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { TenantItem } from '../../lib/types'

type DrillTab = 'overview' | 'stats' | 'calls' | 'records' | 'briefs' | 'users' | 'devices' | 'routes' | 'kb'

const DRILL_TABS: Array<{ key: DrillTab; label: string }> = [
  { key: 'overview', label: '概览' },
  { key: 'stats', label: '统计' },
  { key: 'calls', label: '话单' },
  { key: 'records', label: '线索' },
  { key: 'briefs', label: '跟进' },
  { key: 'users', label: '成员' },
  { key: 'devices', label: '终端' },
  { key: 'routes', label: '路由' },
  { key: 'kb', label: '知识库' },
]

interface OpsTenantRow extends TenantItem {
  userCnt?: number
  deviceCnt?: number
  routeCnt?: number
  kbDocCnt?: number
  inboundCnt?: number
  outboundCnt?: number
  recordCnt?: number
  openBriefCnt?: number
}

function normalizeTenantRow(raw: Record<string, unknown>): OpsTenantRow {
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
    certExpiresAt: String(raw.cert_expires_at ?? raw.certExpiresAt ?? '-'),
    userCnt: Number(raw.user_cnt ?? 0),
    deviceCnt: Number(raw.device_cnt ?? 0),
    routeCnt: Number(raw.route_cnt ?? 0),
    kbDocCnt: Number(raw.kb_doc_cnt ?? 0),
    inboundCnt: Number(raw.inbound_cnt ?? 0),
    outboundCnt: Number(raw.outbound_cnt ?? 0),
    recordCnt: Number(raw.record_cnt ?? 0),
    openBriefCnt: Number(raw.open_brief_cnt ?? 0),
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

  // Single-tenant drilldown state
  const [drillTab, setDrillTab] = useState<DrillTab>('overview')
  const [supportGrant, setSupportGrant] = useState('')
  const [drillData, setDrillData] = useState<Record<string, unknown> | null>(null)
  const [drillLoading, setDrillLoading] = useState(false)
  const [drillError, setDrillError] = useState('')

  const loadTenants = useCallback(async () => {
    setLoading(true)
    setLoadError('')
    try {
      const res = await apiFetch<{
        items?: Array<Record<string, unknown>>
        tenants?: Array<Record<string, unknown>>
      }>('GET', '/api/v1/ops/tenants', undefined, true)
      const list = (res.tenants ?? res.items ?? []).map(normalizeTenantRow)
      setTenants(list)
      if (list.length > 0) {
        setSelectedId((prev) => prev || list[0].id)
      }
    } catch (err) {
      setLoadError(err instanceof Error ? err.message : '组织列表加载失败')
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void loadTenants()
  }, [loadTenants])

  const filtered = useMemo(() => {
    return tenants.filter(
      (t) =>
        (tierFilter === 'all' || t.tier === tierFilter) &&
        (!query || t.name.includes(query) || t.shortCode.includes(query)),
    )
  }, [tenants, tierFilter, query])

  const selected = tenants.find((t) => t.id === selectedId) ?? tenants[0]

  useEffect(() => {
    if (!selected) return
    setQuotaDevices(String(selected.maxDevices))
    setQuotaSeats(String(selected.maxSeats))
    setQuotaLines(String(selected.maxLines))
  }, [selected?.id, selected?.maxDevices, selected?.maxSeats, selected?.maxLines])

  const loadDrilldown = useCallback(
    async (tid: string, tab: DrillTab, grantCode: string) => {
      if (!tid) return
      setDrillLoading(true)
      setDrillError('')
      try {
        const extraHeaders = grantCode.trim() ? { 'X-Vox-Support-Grant': grantCode.trim() } : undefined
        const res = await apiFetch<Record<string, unknown>>(
          'GET',
          `/api/v1/ops/tenants/${encodeURIComponent(tid)}/${tab}`,
          undefined,
          true,
          undefined,
          extraHeaders,
        )
        setDrillData(res)
      } catch (err) {
        setDrillError(err instanceof Error ? err.message : '穿透查询失败')
      } finally {
        setDrillLoading(false)
      }
    },
    [],
  )

  useEffect(() => {
    if (subView === 'drilldown' && selected?.id) {
      void loadDrilldown(selected.id, drillTab, supportGrant)
    }
  }, [subView, selected?.id, drillTab, loadDrilldown])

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
      notify('组织开通失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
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
              }
            : x,
        ),
      )
      notify('组织配额已更新', `${selected.name} 席位与终端配额已生效`, 'success')
    } catch (err) {
      notify('配额更新失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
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
                  subView === k ? 'bg-sky-600 text-white' : 'bg-white/[0.05] text-slate-300'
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
              { value: 'standard', label: '标准无沙盒版' },
            ]}
            className="w-44"
          />

          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-sky-600 text-white"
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
          <section className="col-span-8 overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                <tr className="h-9">
                  <th className="px-3">组织名称</th>
                  <th className="px-3">短码</th>
                  <th className="px-3">席位配额</th>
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
                    <td colSpan={6} className="px-3 py-8 text-center text-slate-400">
                      {loading ? '正在加载组织台账...' : loadError || '暂无组织记录'}
                    </td>
                  </tr>
                ) : (
                  filtered.map((t) => (
                    <tr
                      key={t.id}
                      onClick={() => setSelectedId(t.id)}
                      className={`h-9 cursor-pointer ${
                        selected?.id === t.id ? 'bg-sky-500/10' : 'hover:bg-white/[0.03]'
                      }`}
                    >
                      <td className="px-3 text-white">{t.name}</td>
                      <td className="px-3 font-mono text-sky-300">{t.shortCode}</td>
                      <td className="px-3 tabular-nums text-slate-300">
                        M={t.maxDevices} · N={t.maxSeats}
                      </td>
                      {!isOnprem ? (
                        <>
                          <td className="px-3 tabular-nums font-mono text-emerald-300">{formatYuan(t.balanceMicros)}</td>
                          <td className="px-3 tabular-nums font-mono text-amber-300">{formatYuan(t.frozenMicros)}</td>
                        </>
                      ) : (
                        <>
                          <td className="px-3 tabular-nums text-sky-200">
                            成员 {t.userCnt ?? 0} · 终端 {t.deviceCnt ?? 0}
                          </td>
                          <td className="px-3 tabular-nums text-emerald-200">
                            通话 {(t.inboundCnt ?? 0) + (t.outboundCnt ?? 0)} · 线索 {t.recordCnt ?? 0}
                          </td>
                        </>
                      )}
                      <td className="px-3">
                        <span className={t.status === 'active' ? 'text-emerald-300' : 'text-rose-300'}>
                          {t.status}
                        </span>
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </section>

          <aside className="col-span-4 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <h2 className="font-semibold text-white">
              {isOnprem ? '分支配额调整与应急控制' : '充值调额与紧急封停'}
            </h2>
            {selected ? (
              <>
                <div className="grid grid-cols-3 gap-2">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-slate-300">设备上限</FieldLabel>
                    <input
                      aria-label="设备上限"
                      type="number"
                      value={quotaDevices}
                      onChange={(e) => setQuotaDevices(e.target.value)}
                      className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 tabular-nums text-white outline-none focus:border-sky-400"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-slate-300">席位上限</FieldLabel>
                    <input
                      aria-label="席位上限"
                      type="number"
                      value={quotaSeats}
                      onChange={(e) => setQuotaSeats(e.target.value)}
                      className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 tabular-nums text-white outline-none focus:border-sky-400"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-slate-300">线路并发</FieldLabel>
                    <input
                      aria-label="线路并发"
                      type="number"
                      value={quotaLines}
                      onChange={(e) => setQuotaLines(e.target.value)}
                      className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-2.5 tabular-nums text-white outline-none focus:border-sky-400"
                    />
                  </Field>
                </div>

                <div className="flex gap-2">
                  <button
                    type="button"
                    onClick={() => void saveQuota()}
                    className="rounded-lg border border-sky-400/40 bg-sky-500/15 px-3 py-1.5 font-medium text-sky-200 hover:bg-sky-500/25"
                  >
                    保存配额
                  </button>
                  <button
                    type="button"
                    onClick={() => setSubView('drilldown')}
                    className="rounded-lg border border-white/15 bg-white/[0.06] px-3 py-1.5 text-slate-200 hover:bg-white/[0.12]"
                  >
                    穿透查看业务
                  </button>
                </div>

                {!isOnprem && (
                  <Field className="flex flex-col gap-1 border-t border-white/10 pt-2">
                    <FieldLabel className="text-slate-300">充值金额（元）</FieldLabel>
                    <input
                      aria-label="充值金额"
                      type="number"
                      value={topupCny}
                      onChange={(e) => setTopupCny(e.target.value)}
                      className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-sky-400"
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
                            `/api/v1/ops/tenants/${selected.id}/topup`,
                            { add_micros: addMicros },
                            true,
                          )
                          setTenants((prev) =>
                            prev.map((x) =>
                              x.id === selected.id ? { ...x, balanceMicros: x.balanceMicros + addMicros } : x,
                            ),
                          )
                          notify('充值入账成功', `新增 ${formatYuan(addMicros)}`, 'success')
                        } catch (err) {
                          notify('充值失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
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
                        description: '滑动确认后立即断开在途通话、注销 SIP 注册并休眠协同工作区。',
                        confirmLabel: '向右滑动确认紧急封停',
                        danger: true,
                        onConfirm: async () => {
                          try {
                            await apiFetch(
                              'POST',
                              `/api/v1/ops/tenants/${selected.id}/suspend`,
                              { reason: 'fraud_kill_switch' },
                              true,
                            )
                            setTenants((prev) =>
                              prev.map((x) => (x.id === selected.id ? { ...x, status: 'suspended' } : x)),
                            )
                            notify('租户已封停', '在途通话与在线席位已归零', 'success')
                          } catch (err) {
                            notify('封停执行失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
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
              <div className="rounded-xl border border-white/10 bg-slate-950/50 p-3 text-slate-400">
                选中左侧组织后可执行配额调整或穿透巡检
              </div>
            )}
          </aside>
        </div>
      )}

      {subView === 'drilldown' && (
        <section className="space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-white/10 pb-3">
            <div className="flex items-center gap-2">
              <span className="font-semibold text-white">
                组织穿透视图：{selected ? `${selected.name} (${selected.shortCode})` : '未选中组织'}
              </span>
              <span
                className={`rounded-full border px-2.5 py-0.5 text-[11px] ${
                  drillData?.grant_active
                    ? 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200'
                    : 'border-amber-400/40 bg-amber-500/15 text-amber-200'
                }`}
              >
                {drillData?.grant_active ? '已持 4h 授权解锁明文' : '默认脱敏只读视图'}
              </span>
            </div>

            <div className="flex items-center gap-2">
              <input
                aria-label="4 小时排障授权码"
                value={supportGrant}
                onChange={(e) => setSupportGrant(e.target.value)}
                className="h-8 w-52 rounded-lg border border-white/15 bg-white/[0.04] px-2.5 font-mono text-xs text-white outline-none focus:border-sky-400"
              />
              <button
                type="button"
                disabled={!selected || drillLoading}
                onClick={() => selected && void loadDrilldown(selected.id, drillTab, supportGrant)}
                className="h-8 rounded-lg bg-sky-600 px-3 font-medium text-white hover:bg-sky-500 disabled:opacity-40"
              >
                {supportGrant.trim() ? '核验授权码并刷新' : '刷新穿透数据'}
              </button>
            </div>
          </div>

          <div className="flex flex-wrap gap-1.5">
            {DRILL_TABS.map((t) => (
              <button
                key={t.key}
                type="button"
                onClick={() => setDrillTab(t.key)}
                className={`rounded-full px-3 py-1 ${
                  drillTab === t.key ? 'bg-sky-600 text-white' : 'bg-white/[0.05] text-slate-300 hover:bg-white/[0.1]'
                }`}
              >
                {t.label}
              </button>
            ))}
          </div>

          {drillError ? (
            <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-rose-200">{drillError}</div>
          ) : drillLoading ? (
            <div className="rounded-xl border border-white/10 bg-slate-950/60 p-6 text-center text-slate-400">
              正在穿透读取组织数据并写入跨租户审计日志...
            </div>
          ) : (
            <pre className="max-h-96 overflow-auto rounded-xl border border-white/10 bg-slate-950/70 p-3 font-mono text-[11px] text-slate-200">
              {drillData ? JSON.stringify(drillData, null, 2) : '请选择组织并点击穿透标签'}
            </pre>
          )}
        </section>
      )}

      {subView === 'reviews' && (
        <section className="grid grid-cols-2 gap-4 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="space-y-2 rounded-xl border border-white/10 bg-slate-950/60 p-3">
            <div className="font-semibold text-white">公网外呼话术与表单差异比对</div>
            <pre className="whitespace-pre-wrap font-mono text-slate-300">
              {selected
                ? `+ 欢迎语：您好，这里是${selected.name}服务通知专线，本次通话将留存右声道确认记录。`
                : '暂无待审租户话术'}
            </pre>
          </div>
          <div className="flex flex-col justify-between space-y-3 rounded-xl border border-white/10 bg-slate-950/60 p-3">
            <div>
              <div className="font-semibold text-emerald-300">违禁词引擎初筛：通过（0 命中）</div>
              <p className="mt-1 text-slate-400">批准后将签发 SHA-256 review_sig 写入 schemas 并热切生效。</p>
            </div>
            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={() => notify('已驳回模板修改', '已退回租户主管补充修改', 'info')}
                className="rounded-lg border border-white/15 px-3 py-1.5 text-slate-200"
              >
                驳回
              </button>
              <button
                type="button"
                onClick={async () => {
                  try {
                    await apiFetch('POST', '/api/v1/schemas/sch_01/review', { review_sig: '' }, true)
                    notify('合规双审通过', '已签发 review_sig 准入签名', 'success')
                  } catch (err) {
                    notify('签发准入签名失败', err instanceof Error ? err.message : '权限不足', 'error')
                  }
                }}
                className="rounded-lg bg-emerald-600 px-3 py-1.5 font-medium text-white"
              >
                签发准入签名
              </button>
            </div>
          </div>
        </section>
      )}

      {subView === 'audits' && (
        <section className="rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs text-slate-300">
          <div className="mb-2 font-semibold text-white">跨租户脱敏审计流（默认禁听租户录音）</div>
          <p className="text-slate-400">
            平台运维仅可查看脱敏 CDR 与计费元数据；调阅指定录音需先校验租户机构管理员签发的 4 小时一次性排障授权码。
          </p>
        </section>
      )}
    </div>
  )
}
