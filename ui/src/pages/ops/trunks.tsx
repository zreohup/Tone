import { useEffect, useState } from 'react'
import { SliderField, SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { SipLadderStep, TrunkItem } from '../../lib/types'

export function TrunksPage() {
  const { openModal, notify } = useAppStore()
  const [pool, setPool] = useState('public_service')
  const [query, setQuery] = useState('')
  const [cooldownThreshold, setCooldownThreshold] = useState(18)
  const [globalCircuit, setGlobalCircuit] = useState(true)
  const [trunks, setTrunks] = useState<TrunkItem[]>([])
  const [ladder, setLadder] = useState<SipLadderStep[]>([])
  const [loadError, setLoadError] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoadError('')
      try {
        const res = await apiFetch<{
          items?: TrunkItem[]
          trunks?: TrunkItem[]
          ladder?: SipLadderStep[]
        }>('GET', '/api/v1/trunks', undefined, true)
        if (cancelled) return
        setTrunks(res.items ?? res.trunks ?? [])
        setLadder(res.ladder ?? [])
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '号池数据加载失败')
        }
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const onlineCount = trunks.filter((t) => t.status === 'online').length

  const assignDid = async () => {
    try {
      await apiFetch(
        'POST',
        '/api/v1/routes',
        {
          code: `pool_${pool}`,
          name: `号池路由 ${pool}`,
          direction: 'outbound',
          did: '+862155009000',
          trunk_id: trunks[0]?.id || 'trk_5060',
          enabled: true,
        },
        true,
      )
      notify('主叫显号池分配完成', `已锁定行业信誉物理隔离池 ${pool}`, 'success')
    } catch (err) {
      notify('号池分配失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p5-2" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <h1 className="text-base font-semibold text-white">号池健康与防封控大盘</h1>
        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索 E164 主叫号或 SBC 网关"
            hintText="检索 E164 主叫号或 SBC 网关"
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
            分配主叫号池
          </GlassActionButton>
        </div>
      </div>

      <div className="grid grid-cols-4 gap-3 text-xs">
        {[
          ['SIP 404/480/604 异常率', '0.0%', 'text-emerald-300'],
          ['183 早媒空号音指纹率', '0.0%', 'text-sky-300'],
          ['200 OK 后短挂率', '0.0%', 'text-amber-300'],
          ['BYOC 5061 在线网关', `${onlineCount} / ${trunks.length}`, 'text-white'],
        ].map(([lbl, val, cls]) => (
          <div key={lbl} className="rounded-xl border border-white/10 bg-[#0d1424] p-3">
            <div className="text-slate-400">{lbl}</div>
            <div className={`mt-1 tabular-nums text-lg font-semibold ${cls}`}>{val}</div>
          </div>
        ))}
      </div>

      <div className="grid grid-cols-12 gap-4">
        <section className="col-span-7 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="flex items-center justify-between">
            <h2 className="font-semibold text-white">5061 BYOC 信令阶梯诊断</h2>
            <button
              type="button"
              onClick={() =>
                openModal({
                  kind: 'confirm_slide',
                  title: '批量隔离或恢复冷却线路',
                  description: '仅作用于主动外呼路线，呼入总机与紧急人工转接永久畅通。',
                  confirmLabel: '向右滑动确认变更',
                  onConfirm: async () => {
                    try {
                      await apiFetch(
                        'POST',
                        '/api/v1/trunks',
                        {
                          id: trunks[0]?.id || 'trk_5060',
                          name: trunks[0]?.name || '运营商主干线',
                          mode: 'carrier_5060',
                          cps_limit: cooldownThreshold,
                          enabled: globalCircuit,
                        },
                        true,
                      )
                      notify('线路池状态已更新', '已同步刷新 Kamailio dispatcher', 'success')
                    } catch (err) {
                      notify('线路变更失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
                      throw err
                    }
                  },
                })
              }
              className="rounded-lg bg-amber-600 px-3 py-1 font-medium text-white"
            >
              批量隔离或恢复
            </button>
          </div>

          <svg viewBox="0 0 540 120" className="w-full rounded-xl border border-white/10 bg-slate-950/70 p-2" role="img" aria-label="SIP 信令阶梯图">
            <line x1="90" y1="15" x2="90" y2="105" stroke="#38bdf8" strokeWidth="1.5" />
            <line x1="450" y1="15" x2="450" y2="105" stroke="#10b981" strokeWidth="1.5" />
            <line x1="90" y1="42" x2="450" y2="42" stroke="#e2e8f0" strokeWidth="1.2" />
            <text x="270" y="36" textAnchor="middle" fill="#cbd5e1" fontSize="11">
              TLS 1.3 REGISTER ($au == $fU) → 200 OK
            </text>
            <line x1="450" y1="80" x2="90" y2="80" stroke="#f59e0b" strokeWidth="1.2" />
            <text x="270" y="74" textAnchor="middle" fill="#fcd34d" fontSize="11">
              25s OPTIONS Keepalive → 200 OK
            </text>
          </svg>

          <div className="space-y-1">
            {ladder.length === 0 ? (
              <div className="rounded-lg bg-white/[0.03] px-3 py-3 text-slate-400">
                {loadError || '暂无实时 SIP 信令诊断记录'}
              </div>
            ) : (
              ladder
                .filter((s) => !query || s.method.includes(query) || s.src.includes(query))
                .map((s) => (
                  <div key={s.seq} className="flex items-center justify-between rounded-lg bg-white/[0.03] px-3 py-1.5 font-mono text-[11px]">
                    <span className="text-slate-400">{s.ts}</span>
                    <span className="text-white">{s.src} → {s.dst}</span>
                    <span className="text-sky-300">{s.method}</span>
                    <span className="text-emerald-300">{s.code} ({s.rttMs}ms)</span>
                  </div>
                ))
            )}
          </div>
        </section>

        <aside className="col-span-5 space-y-4 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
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
          <div className="rounded-xl border border-white/10 bg-slate-950/60 p-3 text-slate-400">
            自动熔断仅冻结 direction=outbound 批量任务；外部呼入咨询与紧急人工接管永久豁免。
          </div>
        </aside>
      </div>
    </div>
  )
}
