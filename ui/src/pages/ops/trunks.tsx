import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useRef, useState } from 'react'
import { SliderField, SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { SipLadderStep, TrunkItem } from '../../lib/types'

interface TenantOption {
  id: string
  name: string
  code: string
}

export function TrunksPage() {
  const { openModal, notify } = useAppStore()
  const [pool, setPool] = useState('public_service')
  const [query, setQuery] = useState('')
  const [cooldownThreshold, setCooldownThreshold] = useState(18)
  const [globalCircuit, setGlobalCircuit] = useState(true)
  const [trunks, setTrunks] = useState<TrunkItem[]>([])
  const [tenants, setTenants] = useState<TenantOption[]>([])
  const [unassignedDids, setUnassignedDids] = useState<string[]>([])
  const [targetTenantId, setTargetTenantId] = useState('')
  const [targetTrunkId, setTargetTrunkId] = useState('')
  const [selectedDid, setSelectedDid] = useState('')
  const [ladder, setLadder] = useState<SipLadderStep[]>([])
  const [loadError, setLoadError] = useState('')
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const loadAll = useCallback(async () => {
    setLoadError('')
    try {
      const [trunkRes, tenantRes] = await Promise.all([
        apiFetch<{
          items?: TrunkItem[]
          trunks?: TrunkItem[]
          ladder?: SipLadderStep[]
          unassigned_dids?: string[]
        }>('GET', '/api/v1/trunks', undefined, true),
        apiFetch<{
          items?: Array<Record<string, unknown>>
          tenants?: Array<Record<string, unknown>>
        }>('GET', '/api/v1/ops/tenants', undefined, true).catch(() => ({})),
      ])
      if (!mountedRef.current) return

      const trunkList = trunkRes.items ?? trunkRes.trunks ?? []
      setTrunks(trunkList)
      setLadder(trunkRes.ladder ?? [])
      const didList = trunkRes.unassigned_dids ?? []
      setUnassignedDids(didList)
      if (trunkList.length > 0) {
        setTargetTrunkId((prev) => prev || trunkList[0].id)
      }
      if (didList.length > 0) {
        setSelectedDid((prev) => prev || didList[0])
      }

      const rawTenants =
        (tenantRes as { tenants?: Array<Record<string, unknown>>; items?: Array<Record<string, unknown>> }).tenants ??
        (tenantRes as { items?: Array<Record<string, unknown>> }).items ??
        []
      const tOpts: TenantOption[] = rawTenants
        .map((r) => ({
          id: String(r.tenant_id ?? r.id ?? ''),
          name: String(r.name ?? ''),
          code: String(r.code ?? ''),
        }))
        .filter((x) => Boolean(x.id))
      setTenants(tOpts)
      if (tOpts.length > 0) {
        setTargetTenantId((prev) => prev || tOpts[0].id)
      }
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '号池与干线数据加载失败，请稍后重试'))
      }
    }
  }, [])

  useEffect(() => {
    void loadAll()
  }, [loadAll])

  const onlineCount = trunks.filter((t) => t.status === 'online').length

  const assignDid = async () => {
    if (!targetTenantId) {
      notify('请选择目标组织', '请先在下方选择接收号码的业务组织', 'error')
      return
    }
    if (!targetTrunkId) {
      notify('请选择真实语音干线', '当前无可用语音干线，请先在托管配置中接入线路', 'error')
      return
    }
    if (!selectedDid.trim()) {
      notify('请选择或填写未分配号码', '请输入合法的主叫外显号码后再执行分配', 'error')
      return
    }
    try {
      await apiFetch(
        'POST',
        '/api/v1/ops/dids/assign',
        {
          tenant_id: targetTenantId,
          trunk_id: targetTrunkId,
          did: selectedDid.trim(),
          pool,
        },
        true,
      )
      notify('主叫显号分配完成', `已将号码 ${selectedDid.trim()} 分配至所选组织`, 'success')
      setSelectedDid('')
      await loadAll()
    } catch (err) {
      notify('主叫号码分配失败', formatUserError(err, '号码分配未能完成，请核对号码是否已被占用'), 'error')
    }
  }

  return (
    <div data-testid="page-p5-2" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <h1 className="text-base font-semibold text-white">号池健康与防封控大盘</h1>
        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索主叫号码或语音网关"
            hintText="检索主叫号码或语音网关"
            onQueryChange={setQuery}
            layers={[
              {
                value: 'trunks',
                label: '网关',
                icon: <span className="text-xs">#</span>,
                items: trunks.map((t) => ({ value: t.id, label: `${t.name} :${t.port}` })),
              },
            ]}
            className="w-64"
          />
          <GlassSelect
            label="行业信誉物理分池"
            value={pool}
            onValueChange={(v) => setPool(v ?? 'public_service')}
            options={[
              { value: 'public_service', label: '公共服务通知池' },
              { value: 'commercial_outbound', label: '商业外呼隔离池' },
            ]}
            className="w-48"
          />
          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-emerald-600 text-white"
            pendingLabel="分配中"
            successLabel="已分配"
            resetAfter={1000}
            onAction={assignDid}
          >
            分配主叫号码
          </GlassActionButton>
        </div>
      </div>

      <div className="grid grid-cols-3 gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">目标接收组织</FieldLabel>
          <select
            aria-label="目标接收组织"
            value={targetTenantId}
            onChange={(e) => setTargetTenantId(e.target.value)}
            className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
          >
            {tenants.length === 0 ? (
              <option value="">暂无可选组织</option>
            ) : (
              tenants.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}（{t.code || t.id}）
                </option>
              ))
            )}
          </select>
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">承载语音干线</FieldLabel>
          <select
            aria-label="承载语音干线"
            value={targetTrunkId}
            onChange={(e) => setTargetTrunkId(e.target.value)}
            className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
          >
            {trunks.length === 0 ? (
              <option value="">暂无已接入干线</option>
            ) : (
              trunks.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}（{t.host ? `${t.host}:${t.port}` : '反向注册'}）
                </option>
              ))
            )}
          </select>
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">待分配主叫号码</FieldLabel>
          {unassignedDids.length > 0 ? (
            <select
              aria-label="待分配主叫号码"
              value={selectedDid}
              onChange={(e) => setSelectedDid(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            >
              {unassignedDids.map((d) => (
                <option key={d} value={d}>
                  {d}
                </option>
              ))}
            </select>
          ) : (
            <input
              aria-label="待分配主叫号码"
              value={selectedDid}
              onChange={(e) => setSelectedDid(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          )}
        </Field>
      </div>

      <div className="grid grid-cols-4 gap-3 text-xs">
        {[
          ['空号与拒接异常率', '0.0%', 'text-emerald-300'],
          ['早媒空号音检出率', '0.0%', 'text-[#81ff07]'],
          ['接通后短挂率', '0.0%', 'text-amber-300'],
          ['在线语音网关数量', `在线 ${onlineCount} 台 · 共 ${trunks.length} 台`, 'text-white'],
        ].map(([lbl, val, cls]) => (
          <div key={lbl} className="rounded-xl border border-white/[0.09] bg-[#171717] p-3">
            <div className="text-[#9b9b9b]">{lbl}</div>
            <div className={`mt-1 tabular-nums text-lg font-semibold ${cls}`}>{val}</div>
          </div>
        ))}
      </div>

      <div className="grid grid-cols-12 gap-4">
        <section className="col-span-7 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
          <div className="flex items-center justify-between">
            <h2 className="font-semibold text-white">专线语音信令阶梯诊断</h2>
            <button
              type="button"
              disabled={!targetTrunkId}
              onClick={() => {
                const chosen = trunks.find((t) => t.id === targetTrunkId)
                if (!chosen) return
                openModal({
                  kind: 'confirm_slide',
                  title: `调整线路 ${chosen.name} 冷却策略`,
                  description: '仅作用于主动外呼任务，呼入总机与紧急人工转接永久畅通。',
                  confirmLabel: '向右滑动确认变更',
                  onConfirm: async () => {
                    try {
                      await apiFetch(
                        'PATCH',
                        `/api/v1/trunks/${encodeURIComponent(chosen.id)}`,
                        {
                          cps_limit: cooldownThreshold,
                          enabled: globalCircuit,
                        },
                        true,
                      )
                      notify('线路池状态已更新', '语音信令调度策略已热生效', 'success')
                    } catch (err) {
                      notify('线路变更失败', formatUserError(err, '无法更新线路策略，请稍后重试'), 'error')
                      throw err
                    }
                  },
                })
              }}
              className="rounded-lg bg-amber-600 px-3 py-1 font-medium text-white disabled:opacity-40"
            >
              批量隔离或恢复
            </button>
          </div>

          <svg viewBox="0 0 540 120" className="w-full rounded-xl border border-white/[0.09] bg-white/[0.04] p-2" role="img" aria-label="语音信令连通阶梯图">
            <line x1="90" y1="15" x2="90" y2="105" stroke="#38bdf8" strokeWidth="1.5" />
            <line x1="450" y1="15" x2="450" y2="105" stroke="#10b981" strokeWidth="1.5" />
            <line x1="90" y1="42" x2="450" y2="42" stroke="#e2e8f0" strokeWidth="1.2" />
            <text x="270" y="36" textAnchor="middle" fill="#cbd5e1" fontSize="11">
              加密注册鉴权 → 200 正常应答
            </text>
            <line x1="450" y1="80" x2="90" y2="80" stroke="#f59e0b" strokeWidth="1.2" />
            <text x="270" y="74" textAnchor="middle" fill="#fcd34d" fontSize="11">
              25 秒心跳保活探测 → 200 正常应答
            </text>
          </svg>

          <div className="space-y-1">
            {ladder.length === 0 ? (
              <div className="rounded-lg bg-white/[0.03] px-3 py-3 text-[#9b9b9b]">
                {loadError || '暂无实时语音信令诊断记录'}
              </div>
            ) : (
              ladder
                .filter((s) => !query || s.method.includes(query) || s.src.includes(query))
                .map((s) => (
                  <div key={s.seq} className="flex items-center justify-between rounded-lg bg-white/[0.03] px-3 py-1.5 font-mono text-[11px]">
                    <span className="text-[#9b9b9b]">{s.ts}</span>
                    <span className="text-white">{s.src} → {s.dst}</span>
                    <span className="text-[#81ff07]">{s.method}</span>
                    <span className="text-emerald-300">{s.code} ({s.rttMs} 毫秒)</span>
                  </div>
                ))
            )}
          </div>
        </section>

        <aside className="col-span-5 space-y-4 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
          <div className="font-semibold text-white">三信号空号熔断策略</div>
          <SliderField
            label="自动冷却触发阈值（百分比）"
            value={cooldownThreshold}
            min={5}
            max={50}
            onValueChange={setCooldownThreshold}
          />
          <SwitchField
            label="全局外呼自动熔断总开关"
            checked={globalCircuit}
            onCheckedChange={setGlobalCircuit}
          />
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-3 text-[#9b9b9b]">
            自动熔断仅冻结主动外呼批量任务；外部呼入咨询与紧急人工接管永久豁免。
          </div>
        </aside>
      </div>
    </div>
  )
}
