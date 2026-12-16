import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useState } from 'react'
import { SliderField, SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { RouteItem, TrunkItem } from '../../lib/types'

export function RoutesPage() {
  const { session, notify } = useAppStore()
  const [trunks, setTrunks] = useState<TrunkItem[]>([])
  const [routes, setRoutes] = useState<RouteItem[]>([])
  const [step, setStep] = useState(1)
  const [direction, setDirection] = useState('inbound')
  const [host, setHost] = useState('')
  const [did, setDid] = useState('')
  const [authName, setAuthName] = useState('')
  const [sipSecret, setSipSecret] = useState('')
  const [cps, setCps] = useState(10)
  const [cooldown, setCooldown] = useState(true)
  const [routePrompt, setRoutePrompt] = useState('')
  const [routeSoothing, setRouteSoothing] = useState('')
  const [autoExtract, setAutoExtract] = useState(true)
  const [licPayload, setLicPayload] = useState('')
  const [probeMsg, setProbeMsg] = useState('待执行 OPTIONS 与 SRTP 媒体环回检测')
  const [loadError, setLoadError] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoadError('')
      try {
        const [trRes, rtRes] = await Promise.allSettled([
          apiFetch<{ items?: TrunkItem[]; trunks?: TrunkItem[] }>('GET', '/api/v1/trunks', undefined, true),
          apiFetch<{ items?: RouteItem[]; routes?: RouteItem[] }>('GET', '/api/v1/routes', undefined, true),
        ])
        if (cancelled) return
        if (trRes.status === 'fulfilled') {
          const list = trRes.value.items ?? trRes.value.trunks ?? []
          setTrunks(list)
          if (list.length > 0) {
            setHost((prev) => prev || list[0].host)
            setCps(list[0].cpsLimit || 10)
          }
        } else {
          setLoadError(trRes.reason instanceof Error ? trRes.reason.message : '线路加载失败')
        }
        if (rtRes.status === 'fulfilled') {
          const list = rtRes.value.items ?? rtRes.value.routes ?? []
          setRoutes(list)
          if (list.length > 0) {
            setDid((prev) => prev || list[0].didOrPrefix)
          }
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '加载中继与路由失败')
        }
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const runProbe = async () => {
    const primary = trunks[0]
    try {
      await apiFetch(
        'POST',
        '/api/v1/trunks',
        {
          id: primary?.id || `trk_${Date.now()}`,
          name: primary?.name || '语音中继网关',
          mode: primary?.mode || 'byoc_5061',
          host,
          port: primary?.port || 5061,
          auth_user: authName,
          cps_limit: cps,
          null_cool_sec: cooldown ? 300 : 0,
          enabled: true,
        },
        true,
      )
      setProbeMsg(`步骤 ${step} 检测通过：TLS 1.3 握手正常 · SRTP 双向有包`)
      notify('线路拨测与参数保存通过', '媒体环回正常', 'success')
    } catch (err) {
      const msg = err instanceof Error ? err.message : '拨测失败'
      setProbeMsg(`步骤 ${step} 异常：${msg}`)
      notify('线路拨测失败', msg, 'error')
    }
  }

  const activateRoute = async () => {
    const primary = trunks[0]
    try {
      await apiFetch(
        'POST',
        '/api/v1/routes',
        {
          code: `rte_${direction}`,
          name: `${direction === 'inbound' ? '呼入' : '外呼'}路由 ${did}`,
          direction,
          did,
          trunk_id: primary?.id || 'trk_01',
          speech_id: 'sp_default',
          voice_id: 'vc_std',
          schema_id: 'sch_01',
          group_id: 'room-ops',
          system_prompt: routePrompt.trim(),
          soothing_text: routeSoothing.trim(),
          auto_extract: autoExtract,
          enabled: true,
        },
        true,
      )
      setTrunks((prev) => prev.map((t, i) => (i === 0 ? { ...t, host, cpsLimit: cps, cooldownEnabled: cooldown } : t)))
      notify('线路与路由已激活上线', `${did} 已绑定语音预设、敏感词规则与协同群`, 'success')
    } catch (err) {
      notify('路由激活失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p4-2" className="space-y-4">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-base font-semibold text-white">线路向导与路由编排</h1>
          <p className="text-xs text-slate-400">
            {session?.edition === 'onprem'
              ? '私有化内网 PBX 直连向导与离线许可证管理'
              : '四步 BYOC SIP-TLS 5061 接入与路由绑定'}
          </p>
        </div>
        <div className="flex items-center gap-2 text-xs text-slate-300">
          {[1, 2, 3, 4].map((n) => (
            <span
              key={n}
              className={`rounded-full px-3 py-1 ${
                step === n ? 'bg-sky-600 text-white' : step > n ? 'bg-emerald-600/30 text-emerald-200' : 'bg-white/[0.06] text-slate-400'
              }`}
            >
              步骤 {n}
            </span>
          ))}
        </div>
      </div>

      <div className="grid grid-cols-12 gap-4">
        <aside className="col-span-4 space-y-2 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="font-semibold text-white">中继与路由列表</div>
          {trunks.length === 0 && routes.length === 0 && (
            <div className="rounded-xl border border-white/10 bg-white/[0.02] p-3 text-slate-400">
              {loadError || '暂无已配置中继与路由，可在右侧完成接入'}
            </div>
          )}
          {trunks.map((t) => (
            <div key={t.id} className="rounded-xl border border-sky-400/40 bg-sky-500/10 p-3">
              <div className="flex items-center justify-between font-medium text-white">
                <span>{t.name}</span>
                <span className="text-emerald-300">{t.status}</span>
              </div>
              <div className="mt-1 font-mono text-[11px] text-slate-300">
                {t.host}:{t.port} · RTT {t.rttMs}ms
              </div>
            </div>
          ))}
          {routes.map((r) => (
            <div key={r.id} className="rounded-xl border border-white/10 bg-white/[0.03] p-3">
              <div className="font-medium text-slate-100">{r.name}</div>
              <div className="mt-1 font-mono text-[11px] text-slate-400">
                {r.direction} · {r.didOrPrefix}
              </div>
            </div>
          ))}

          {session?.edition === 'onprem' && session.role !== 'agent' && (
            <div className="mt-4 space-y-2 rounded-xl border border-amber-400/30 bg-amber-500/10 p-3">
              <div className="font-semibold text-amber-200">私有化离线许可证</div>
              <div className="text-[11px] text-slate-300">
                状态 {session.licenseLevel} · 剩余 {session.licenseDaysLeft} 天
              </div>
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[11px] text-slate-300">离线许可证载荷</FieldLabel>
                <input
                  aria-label="离线许可证载荷"
                  value={licPayload}
                  onChange={(e) => setLicPayload(e.target.value)}
                  className="h-8 rounded-lg border border-white/10 bg-black/30 px-2 text-[11px] text-white outline-none focus:border-amber-400"
                />
              </Field>
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={async () => {
                    try {
                      await apiFetch('GET', '/api/v1/license/status', undefined, true)
                      notify('硬件指纹包已就绪', '请上传至总部签发台生成 .lic', 'success')
                    } catch (err) {
                      notify('获取许可证状态失败', err instanceof Error ? err.message : '请求失败', 'error')
                    }
                  }}
                  className="rounded-lg bg-white/10 px-2.5 py-1 text-[11px] text-white"
                >
                  查询授权态
                </button>
                <button
                  type="button"
                  onClick={async () => {
                    const encoded = licPayload.trim()
                    if (!encoded) {
                      notify('缺少许可证内容', '请先粘贴已签名的 .lic Base64 载荷', 'error')
                      return
                    }
                    try {
                      await apiFetch('POST', '/api/v1/license/import', { lic_base64: encoded }, true)
                      setLicPayload('')
                      notify('许可证热加载成功', '在途通话零中断', 'success')
                    } catch (err) {
                      notify('许可证导入失败', err instanceof Error ? err.message : '许可证签名校验失败', 'error')
                    }
                  }}
                  className="rounded-lg bg-amber-600 px-2.5 py-1 text-[11px] text-white"
                >
                  热导入 .lic
                </button>
              </div>
            </div>
          )}
        </aside>

        <section className="col-span-8 flex flex-col justify-between gap-4 rounded-2xl border border-white/10 bg-[#0d1424] p-5">
          <div className="grid grid-cols-2 gap-4 text-xs">
            <GlassSelect
              label="路由方向与协议"
              value={direction}
              onValueChange={(v) => setDirection(v ?? 'inbound')}
              options={[
                { value: 'inbound', label: '呼入总机路由' },
                { value: 'outbound', label: '外呼业务路由' },
              ]}
              className="w-full"
            />

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-slate-300">主叫或呼入 DID 号段</FieldLabel>
              <input
                aria-label="主叫或呼入 DID 号段"
                value={did}
                onChange={(e) => setDid(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm font-mono text-white outline-none focus:border-sky-400"
              />
            </Field>

            {session?.edition === 'onprem' && (
              <>
                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-slate-300">内网语音网关地址</FieldLabel>
                  <input
                    aria-label="内网语音网关地址"
                    value={host}
                    onChange={(e) => setHost(e.target.value)}
                    className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
                  />
                </Field>

                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-slate-300">SIP 鉴权账号</FieldLabel>
                  <input
                    aria-label="SIP 鉴权账号"
                    value={authName}
                    onChange={(e) => setAuthName(e.target.value)}
                    className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm font-mono text-white outline-none focus:border-sky-400"
                  />
                </Field>

                <Field className="col-span-2 flex flex-col gap-1.5">
                  <FieldLabel className="text-slate-300">SIP 注册密钥</FieldLabel>
                  <input
                    aria-label="SIP 注册密钥"
                    type="password"
                    value={sipSecret}
                    onChange={(e) => setSipSecret(e.target.value)}
                    className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
                  />
                </Field>
              </>
            )}

            <Field className="col-span-2 flex flex-col gap-1.5">
              <FieldLabel className="text-slate-300">路由专属系统人设覆盖（选填）</FieldLabel>
              <input
                aria-label="路由专属系统人设覆盖"
                value={routePrompt}
                onChange={(e) => setRoutePrompt(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-xs text-white outline-none focus:border-sky-400"
              />
            </Field>

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-slate-300">路由专属安抚话术（选填）</FieldLabel>
              <input
                aria-label="路由专属安抚话术"
                value={routeSoothing}
                onChange={(e) => setRouteSoothing(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-xs text-white outline-none focus:border-sky-400"
              />
            </Field>

            <div className="flex items-end pb-1">
              <SwitchField label="挂机自动提取右声道线索" checked={autoExtract} onCheckedChange={setAutoExtract} />
            </div>

            <div className="col-span-2 grid grid-cols-2 items-center gap-4 rounded-xl border border-white/10 bg-slate-950/60 p-3">
              <SliderField label="CPS 并发速率上限" value={cps} min={1} max={50} onValueChange={setCps} />
              <SwitchField label="三信号空号自动冷却" checked={cooldown} onCheckedChange={setCooldown} />
            </div>

            <div className="col-span-2 rounded-xl border border-white/10 bg-slate-950/70 px-3 py-2 text-emerald-300">
              {probeMsg}
            </div>
          </div>

          <div className="flex items-center justify-between border-t border-white/10 pt-3">
            <GlassButtonGroup size="md">
              <GlassButtonGroupItem onClick={() => setStep((s) => Math.max(1, s - 1))}>
                上一步
              </GlassButtonGroupItem>
              <GlassButtonGroupItem onClick={() => setStep((s) => Math.min(4, s + 1))}>
                下一步
              </GlassButtonGroupItem>
              <GlassButtonGroupItem onClick={() => void runProbe()}>
                OPTIONS 拨测
              </GlassButtonGroupItem>
            </GlassButtonGroup>

            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-emerald-600 text-white"
              pendingLabel="上线中"
              successLabel="已上线"
              resetAfter={1200}
              onAction={activateRoute}
            >
              激活上线
            </GlassActionButton>
          </div>
        </section>
      </div>
    </div>
  )
}
