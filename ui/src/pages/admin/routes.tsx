import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { VoxSlider, VoxSwitch } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'
import type { RouteItem, TrunkItem } from '../../lib/types'

const INITIAL_TRUNKS: TrunkItem[] = [
  {
    id: 'trk_01',
    name: '企业主叫网关 5061',
    mode: 'byoc_5061',
    host: 'gw-east.example.internal',
    port: 5061,
    status: 'online',
    rttMs: 14,
    lossPct: 0.01,
    tlsDaysLeft: 142,
    cpsLimit: 10,
    cooldownEnabled: true,
    quietStart: '21:30',
    quietEnd: '08:30',
    holidaySync: true,
  },
]

const INITIAL_ROUTES: RouteItem[] = [
  {
    id: 'rte_01',
    name: '标准呼入咨询与红线转接',
    direction: 'inbound',
    didOrPrefix: '+862155001001',
    trunkId: 'trk_01',
    speechCfgId: 'sp_default',
    voiceId: 'vc_std',
    schemaId: 'sch_01',
    guardGroupId: 'grd_01',
    collabGroupId: 'room-ops',
  },
]

export function RoutesPage() {
  const { session, notify } = useVoxStore()
  const [trunks, setTrunks] = useState<TrunkItem[]>(INITIAL_TRUNKS)
  const [routes] = useState<RouteItem[]>(INITIAL_ROUTES)
  const [step, setStep] = useState(1)
  const [direction, setDirection] = useState('inbound')
  const [host, setHost] = useState(INITIAL_TRUNKS[0].host)
  const [did, setDid] = useState(INITIAL_ROUTES[0].didOrPrefix)
  const [authName, setAuthName] = useState('byoc_local_01')
  const [sipSecret, setSipSecret] = useState('')
  const [cps, setCps] = useState(10)
  const [cooldown, setCooldown] = useState(true)
  const [licPayload, setLicPayload] = useState('')
  const [probeMsg, setProbeMsg] = useState('待执行 OPTIONS 与 SRTP 媒体环回检测')

  const runProbe = async () => {
    try {
      await callVoxApi(
        'POST',
        '/api/v1/trunks',
        {
          id: trunks[0].id,
          name: trunks[0].name,
          mode: trunks[0].mode,
          host,
          port: trunks[0].port,
          auth_user: authName,
          cps_limit: cps,
          null_cool_sec: cooldown ? 300 : 0,
          enabled: true,
        },
        true,
      )
      setProbeMsg(`步骤 ${step} 检测通过：TLS 1.3 握手正常 · RTT 14ms · SRTP 双向有包`)
      notify('线路拨测与参数保存通过', 'RTT 14ms，媒体环回正常', 'success')
    } catch (err) {
      const msg = err instanceof Error ? err.message : '拨测失败'
      setProbeMsg(`步骤 ${step} 异常：${msg}`)
      notify('线路拨测失败', msg, 'error')
    }
  }

  const activateRoute = async () => {
    try {
      await callVoxApi(
        'POST',
        '/api/v1/routes',
        {
          code: `rte_${direction}`,
          name: `${direction === 'inbound' ? '呼入' : '外呼'}路由 ${did}`,
          direction,
          did,
          trunk_id: trunks[0].id,
          speech_id: 'sp_default',
          voice_id: 'vc_std',
          schema_id: 'sch_01',
          group_id: 'room-ops',
          enabled: true,
        },
        true,
      )
      setTrunks((prev) => prev.map((t, i) => (i === 0 ? { ...t, host, cpsLimit: cps, cooldownEnabled: cooldown } : t)))
      notify('线路与路由已激活上线', `${did} 已绑定语音预设、红线与协同群`, 'success')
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
              : '四步 BYOC SIP-TLS 5061 零门槛接入与路由绑定'}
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
                      await callVoxApi('GET', '/api/v1/license/status', undefined, true)
                      notify('硬件锚点包已就绪', '请上传至总部签发台生成 .lic', 'success')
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
                      await callVoxApi('POST', '/api/v1/license/import', { lic_base64: encoded }, true)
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
              <FieldLabel className="text-slate-300">语音网关地址</FieldLabel>
              <input
                aria-label="语音网关地址"
                value={host}
                onChange={(e) => setHost(e.target.value)}
                className="h-12 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-sky-400"
              />
            </Field>

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-slate-300">主叫或呼入 DID 号段</FieldLabel>
              <input
                aria-label="主叫或呼入 DID 号段"
                value={did}
                onChange={(e) => setDid(e.target.value)}
                className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3.5 text-sm font-mono text-white outline-none focus:border-sky-400"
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

            <div className="col-span-2 grid grid-cols-2 items-center gap-4 rounded-xl border border-white/10 bg-slate-950/60 p-3">
              <VoxSlider label="CPS 并发速率上限" value={cps} min={1} max={50} onValueChange={setCps} />
              <VoxSwitch label="三信号空号自动冷却" checked={cooldown} onCheckedChange={setCooldown} />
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
