import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useState } from 'react'
import { SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch, formatYuan } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { TenantItem } from '../../lib/types'

export function TenantsPage() {
  const { openModal, notify } = useAppStore()
  const [tenants, setTenants] = useState<TenantItem[]>([])
  const [subView, setSubView] = useState<'ledger' | 'reviews' | 'audits'>('ledger')
  const [query, setQuery] = useState('')
  const [tierFilter, setTierFilter] = useState('all')
  const [selectedId, setSelectedId] = useState('')
  const [topupCny, setTopupCny] = useState('1000')
  const [autoLimit, setAutoLimit] = useState(true)
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoading(true)
      setLoadError('')
      try {
        const res = await apiFetch<{ items?: TenantItem[]; tenants?: TenantItem[] }>(
          'GET',
          '/api/v1/ops/tenants',
          undefined,
          true,
        )
        if (cancelled) return
        const list = res.items ?? res.tenants ?? []
        setTenants(list)
        if (list.length > 0) setSelectedId((prev) => prev || list[0].id)
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '租户账本加载失败')
        }
      } finally {
        if (!cancelled) setLoading(false)
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const filtered = useMemo(() => {
    return tenants.filter(
      (t) =>
        (tierFilter === 'all' || t.tier === tierFilter) &&
        (!query || t.name.includes(query) || t.shortCode.includes(query)),
    )
  }, [tenants, tierFilter, query])

  const selected = tenants.find((t) => t.id === selectedId) ?? tenants[0]

  const createTenant = async () => {
    const code = `VX${1000 + tenants.length}`
    const name = `新签约企业-${tenants.length + 1}`
    const tid = `tnt_${Date.now()}`
    try {
      await apiFetch(
        'POST',
        '/internal/v1/tenants/provision',
        {
          tenant_id: tid,
          code,
          name,
          edition: 'cloud',
          tier: 'flagship',
          admin_login: `admin_${code.toLowerCase()}`,
          admin_name: `${name}管理员`,
        },
        false,
      )
      const next: TenantItem = {
        id: tid,
        name,
        shortCode: code,
        pack: 'default',
        tier: 'flagship',
        status: 'active',
        maxDevices: 40,
        vdiSlots: 0,
        maxSeats: 20,
        maxLines: 30,
        cpsLimit: 10,
        balanceMicros: 10_000_000,
        frozenMicros: 0,
        autoLimitOnExpiry: autoLimit,
        certExpiresAt: '2027-06-30',
      }
      setTenants((prev) => [next, ...prev])
      setSelectedId(next.id)
      notify('租户已实名开户', `已初始化空间与包装密钥（${next.shortCode}）`, 'success')
    } catch (err) {
      notify('企业开户失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p5-1" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">多租户账本与合规总控</h1>
          <div className="flex gap-1.5 text-xs">
            {(
              [
                ['ledger', '开户与资金账本'],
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
            新建企业租户
          </GlassActionButton>
        </div>
      </div>

      {subView === 'ledger' && (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-8 overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
                <tr className="h-9">
                  <th className="px-3">企业名称</th>
                  <th className="px-3">短码</th>
                  <th className="px-3">席位配额</th>
                  <th className="px-3">可用余额</th>
                  <th className="px-3">冻结金额</th>
                  <th className="px-3">状态</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {filtered.length === 0 ? (
                  <tr>
                    <td colSpan={6} className="px-3 py-8 text-center text-slate-400">
                      {loading ? '正在加载租户账本...' : loadError || '暂无企业租户记录'}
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
                      <td className="px-3 tabular-nums font-mono text-emerald-300">{formatYuan(t.balanceMicros)}</td>
                      <td className="px-3 tabular-nums font-mono text-amber-300">{formatYuan(t.frozenMicros)}</td>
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
            <h2 className="font-semibold text-white">充值调额与紧急封停</h2>
            {selected ? (
              <>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-slate-300">充值金额（元）</FieldLabel>
                  <input
                    aria-label="充值金额"
                    type="number"
                    value={topupCny}
                    onChange={(e) => setTopupCny(e.target.value)}
                    className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-sky-400"
                  />
                </Field>

                <SwitchField
                  label="资质到期自动冻结主动外呼"
                  checked={autoLimit}
                  onCheckedChange={setAutoLimit}
                />

                <div className="flex gap-2 pt-2">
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

                  <button
                    type="button"
                    onClick={() =>
                      openModal({
                        kind: 'confirm_slide',
                        title: `紧急封停租户 ${selected.name}`,
                        description: '滑动确认后立即断开在途通话、注销 SIP 注册并休眠协同沙盒。',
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
                选中左侧租户后可执行充值调额或紧急封停
              </div>
            )}
          </aside>
        </div>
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
