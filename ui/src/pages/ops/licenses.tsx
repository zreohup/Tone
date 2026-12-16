import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useState } from 'react'
import { CheckboxField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButton } from '../../components/liquid-glass/glass-button'
import { GlassDateReel } from '../../components/liquid-glass/glass-date-reel'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

export function LicensesPage() {
  const { openModal, notify } = useAppStore()
  const [reqHash, setReqHash] = useState('')
  const [tier, setTier] = useState('baremetal')
  const [maxDevices, setMaxDevices] = useState(64)
  const [vdiSlots, setVdiSlots] = useState(16)
  const [maxSeats, setMaxSeats] = useState(24)
  const [expiresAt, setExpiresAt] = useState('2027-12-31')
  const [packDefault, setPackDefault] = useState(true)
  const [issuedResult, setIssuedResult] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      try {
        const res = await apiFetch<{ fingerprint?: string; req_hash?: string }>(
          'GET',
          '/api/v1/license/fingerprint',
          undefined,
          true,
        )
        if (!cancelled && (res.fingerprint || res.req_hash)) {
          setReqHash(res.fingerprint || res.req_hash || '')
        }
      } catch {
        // leave input empty for manual load
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const validateQuotas = (): string | null => {
    if (maxDevices < maxSeats) return `设备上限 M (${maxDevices}) 不可小于席位上限 N (${maxSeats})`
    if (vdiSlots > maxDevices) return `VDI 槽位数 (${vdiSlots}) 不可大于设备上限 M (${maxDevices})`
    return null
  }

  const doIssue = async () => {
    const err = validateQuotas()
    if (err) {
      notify('配额校验拦截', err, 'error')
      return
    }
    const payload = {
      tenant_id: 'local',
      serial_no: `lic_${Date.now()}`,
      profile: tier,
      req_hash: reqHash.trim(),
      tag16: 0x2b91,
      max_devices: maxDevices,
      vdi_slots: vdiSlots,
      max_seats: maxSeats,
      max_lines: Math.max(maxSeats * 2, 30),
      packs: packDefault ? ['default'] : [],
    }
    if (maxDevices >= 100 || maxSeats >= 50) {
      openModal({
        kind: 'confirm_slide',
        title: '高配额离线许可证签发复核',
        description: `拟签发 M=${maxDevices}, VDI=${vdiSlots}, N=${maxSeats}，确认生成离线授权文件。`,
        confirmLabel: '向右滑动确认签发 .lic',
        onConfirm: async () => {
          try {
            await apiFetch('POST', '/api/v1/ops/licenses/issue', payload, true)
            setIssuedResult('已签发离线授权文件 .lic')
            notify('离线许可证签发完成', '已生成对应硬件指纹授权文件', 'success')
          } catch (err) {
            notify('签发失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
            throw err
          }
        },
      })
      return
    }
    try {
      await apiFetch('POST', '/api/v1/ops/licenses/issue', payload, true)
      setIssuedResult('已签发离线授权文件 .lic')
      notify('离线许可证签发完成', '已完成离线签名封装', 'success')
    } catch (err) {
      notify('签发离线许可证失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p5-3" className="mx-auto max-w-4xl space-y-4 rounded-2xl border border-white/10 bg-[#0d1424] p-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-base font-semibold text-white">私有化离线许可证签发台</h1>
          <p className="text-xs text-slate-400">
            绑定硬件指纹并签发离线授权文件
          </p>
        </div>

        <GlassButton
          size="md"
          onClick={async () => {
            try {
              const res = await apiFetch<{ fingerprint?: string }>('GET', '/api/v1/license/fingerprint', undefined, true)
              if (res.fingerprint) setReqHash(res.fingerprint)
              notify('已载入客户指纹包', '已完成硬件指纹结构校验', 'info')
            } catch (err) {
              notify('载入指纹包失败', err instanceof Error ? err.message : '请手工粘贴 .voxreq 摘要', 'error')
            }
          }}
        >
          载入 .voxreq 指纹包
        </GlassButton>
      </div>

      <div className="grid grid-cols-2 gap-4 text-xs">
        <GlassSelect
          label="部署硬件档位"
          value={tier}
          onValueChange={(v) => setTier(v ?? 'baremetal')}
          options={[
            { value: 'baremetal', label: '物理裸金属（四锚点耦合）' },
            { value: 'virtualized', label: '虚拟化集群（三稳态锚点与 72h 宽限）' },
          ]}
          className="w-full"
        />

        <Field className="flex flex-col gap-1.5">
          <FieldLabel className="text-slate-300">客户硬件指纹摘要</FieldLabel>
          <input
            aria-label="客户硬件指纹摘要"
            value={reqHash}
            onChange={(e) => setReqHash(e.target.value)}
            className="h-12 rounded-xl border border-white/10 bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-slate-300">授权设备池上限 M</FieldLabel>
          <input
            aria-label="授权设备池上限 M"
            type="number"
            value={maxDevices}
            onChange={(e) => setMaxDevices(Number(e.target.value))}
            className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-slate-300">还原型 VDI 浮动槽位数</FieldLabel>
          <input
            aria-label="还原型 VDI 浮动槽位数"
            type="number"
            value={vdiSlots}
            onChange={(e) => setVdiSlots(Number(e.target.value))}
            className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-slate-300">并发话务席位上限 N</FieldLabel>
          <input
            aria-label="并发话务席位上限 N"
            type="number"
            value={maxSeats}
            onChange={(e) => setMaxSeats(Number(e.target.value))}
            className="h-10 rounded-xl border border-white/10 bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <div className="flex flex-col gap-1">
          <span className="text-slate-300">授权到期日</span>
          <GlassDateReel
            mode="date"
            aria-label="授权到期日"
            value={expiresAt}
            onValueChange={(v) => v && setExpiresAt(v)}
          />
        </div>
      </div>

      <div className="flex items-center justify-between rounded-xl border border-white/10 bg-slate-950/60 p-3">
        <CheckboxField label="授权通用标准行业包" checked={packDefault} onCheckedChange={setPackDefault} />
        <button
          type="button"
          onClick={() => {
            notify('时钟纠偏摘要已生成', `硬件指纹 ${reqHash || '未载入'}（请由离线签名机签发纠偏码）`, 'info')
          }}
          className="text-xs text-indigo-300 hover:underline"
        >
          生成时钟纠偏摘要
        </button>
      </div>

      {issuedResult && (
        <div className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 px-3 py-2 text-xs text-emerald-200">
          {issuedResult}
        </div>
      )}

      <div className="flex h-10 items-center justify-end border-t border-white/10 pt-3">
        <GlassActionButton
          size="md"
          material="tinted"
          className="bg-indigo-600 text-white"
          pendingLabel="签发封装中"
          successLabel="已签发"
          resetAfter={1200}
          onAction={doIssue}
        >
          签发离线许可证
        </GlassActionButton>
      </div>
    </div>
  )
}
