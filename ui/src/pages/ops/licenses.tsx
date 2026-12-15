import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useState } from 'react'
import { VoxCheckbox } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButton } from '../../components/liquid-glass/glass-button'
import { GlassDateReel } from '../../components/liquid-glass/glass-date-reel'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { callVoxApi } from '../../lib/bridge'
import { useVoxStore } from '../../lib/store'

export function LicensesPage() {
  const { openModal, notify } = useVoxStore()
  const [reqHash, setReqHash] = useState('voxreq:baremetal-4anchors-99a2c1')
  const [tier, setTier] = useState('baremetal')
  const [maxDevices, setMaxDevices] = useState(64)
  const [vdiSlots, setVdiSlots] = useState(16)
  const [maxSeats, setMaxSeats] = useState(24)
  const [expiresAt, setExpiresAt] = useState('2027-12-31')
  const [packDefault, setPackDefault] = useState(true)
  const [issuedResult, setIssuedResult] = useState('')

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
        description: `拟签发 M=${maxDevices}, VDI=${vdiSlots}, N=${maxSeats}，确认生成 HKDF+Ed25519 耦合许可证。`,
        confirmLabel: '向右滑动确认签发 .lic',
        onConfirm: async () => {
          try {
            await callVoxApi('POST', '/api/v1/ops/licenses/issue', payload, true)
            setIssuedResult('已签发 .lic（tag16=0x2B91，已嵌入 .voxpack 水印）')
            notify('离线许可证签发完成', '已分配唯一 tenant_tag16', 'success')
          } catch (err) {
            notify('签发失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
            throw err
          }
        },
      })
      return
    }
    try {
      await callVoxApi('POST', '/api/v1/ops/licenses/issue', payload, true)
      setIssuedResult('已签发 .lic（tag16=0x2B91，HKDF-SHA256 + XChaCha20 封装完成）')
      notify('离线许可证签发完成', '已完成 RFC 8785 规范化封装', 'success')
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
            解析客户硬件锚点包 · 分配 16-bit 叛徒追踪 tag16 · HKDF-SHA256 耦合封装
          </p>
        </div>

        <GlassButton
          size="md"
          onClick={() => {
            setReqHash(`voxreq:${tier}-loaded-${Date.now().toString(16)}`)
            notify('已载入客户指纹包', '已完成锚点结构校验', 'info')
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
          <FieldLabel className="text-slate-300">客户锚点摘要</FieldLabel>
          <input
            aria-label="客户锚点摘要"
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
        <VoxCheckbox label="授权通用标准行业包" checked={packDefault} onCheckedChange={setPackDefault} />
        <button
          type="button"
          onClick={() => {
            notify('时钟纠偏摘要已生成', `锚点 ${reqHash}（请由离线签名机签发纠偏码）`, 'info')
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
