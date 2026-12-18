import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useState } from 'react'
import { CheckboxField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButton } from '../../components/liquid-glass/glass-button'
import { GlassDateReel } from '../../components/liquid-glass/glass-date-reel'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

interface TenantOption {
  id: string
  name: string
  code: string
}

export function parseIssuedLicenseResponse(res: {
  lic_base64?: unknown
  license?: unknown
  pushed?: unknown
  activated?: unknown
}): { licBase64: string; pushed: boolean } {
  const licBase64 = typeof res.lic_base64 === 'string' ? res.lic_base64 : ''
  const pushed = Boolean(res.pushed ?? res.activated)
  return { licBase64, pushed }
}

export function LicensesPage() {
  const { openModal, notify } = useAppStore()
  const [tenants, setTenants] = useState<TenantOption[]>([])
  const [targetTenantId, setTargetTenantId] = useState('local')
  const [reqHash, setReqHash] = useState('')
  const [tier, setTier] = useState('baremetal')
  const [maxDevices, setMaxDevices] = useState(64)
  const [vdiSlots, setVdiSlots] = useState(16)
  const [maxSeats, setMaxSeats] = useState(24)
  const [expiresAt, setExpiresAt] = useState('2027-12-31')
  const [packDefault, setPackDefault] = useState(true)
  const [pushActivate, setPushActivate] = useState(false)
  const [issuedLic, setIssuedLic] = useState('')
  const [issuedSummary, setIssuedSummary] = useState('')
  const [clockGrantResult, setClockGrantResult] = useState('')

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      try {
        const [fpRes, tRes] = await Promise.all([
          apiFetch<{ fingerprint_sha256?: string; fingerprint?: string; req_hash?: string }>(
            'GET',
            '/api/v1/license/fingerprint',
            undefined,
            true,
          ).catch(() => ({})),
          apiFetch<{
            items?: Array<Record<string, unknown>>
            tenants?: Array<Record<string, unknown>>
          }>('GET', '/api/v1/ops/tenants', undefined, true).catch(() => ({})),
        ])
        if (cancelled) return
        const fp =
          (fpRes as { fingerprint_sha256?: string; fingerprint?: string; req_hash?: string }).fingerprint_sha256 ||
          (fpRes as { fingerprint?: string }).fingerprint ||
          (fpRes as { req_hash?: string }).req_hash ||
          ''
        if (fp) setReqHash(fp)

        const rawList =
          (tRes as { tenants?: Array<Record<string, unknown>>; items?: Array<Record<string, unknown>> }).tenants ??
          (tRes as { items?: Array<Record<string, unknown>> }).items ??
          []
        const opts: TenantOption[] = rawList
          .map((r) => ({
            id: String(r.tenant_id ?? r.id ?? ''),
            name: String(r.name ?? ''),
            code: String(r.code ?? ''),
          }))
          .filter((x) => Boolean(x.id))
        setTenants(opts)
        if (opts.length > 0) {
          setTargetTenantId(opts[0].id)
        }
      } catch {
        // leave defaults for manual entry
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const validateQuotas = (): string | null => {
    if (maxDevices < maxSeats) return `授权设备上限（${maxDevices}）不能小于并发席位上限（${maxSeats}）`
    if (vdiSlots > maxDevices) return `云桌面浮动槽位（${vdiSlots}）不能大于授权设备上限（${maxDevices}）`
    return null
  }

  const executeIssue = async () => {
    const expMs = Date.parse(expiresAt)
    const validDays = Number.isFinite(expMs) ? Math.max(1, Math.ceil((expMs - Date.now()) / 86_400_000)) : 365
    const fp = reqHash.trim()
    const payload = {
      tenant_id: targetTenantId || 'local',
      serial_no: `lic_${Date.now()}`,
      profile: tier,
      fingerprint_sha256: fp,
      req_hash: fp,
      max_devices: maxDevices,
      vdi_slots: vdiSlots,
      max_seats: maxSeats,
      max_lines: Math.max(maxSeats * 2, 30),
      expires_at: expiresAt,
      valid_days: validDays,
      packs: packDefault ? ['default'] : [],
      push_activate: pushActivate,
    }
    const res = await apiFetch<{
      lic_base64?: string
      license?: Record<string, unknown>
      pushed?: boolean
      activated?: boolean
    }>('POST', '/api/v1/ops/licenses/issue', payload, true)
    const { licBase64, pushed } = parseIssuedLicenseResponse(res)
    setIssuedLic(licBase64)
    setIssuedSummary(
      pushed
        ? '已完成离线许可签发并自动推送激活至目标机构分支'
        : '已完成离线许可签发，可复制或下载许可文件交付客户导入',
    )
    notify('离线许可证签发完成', '已生成绑定目标硬件指纹的签名授权文件', 'success')
  }

  const doIssue = async () => {
    const err = validateQuotas()
    if (err) {
      notify('配额校验未通过', err, 'error')
      return
    }
    if (maxDevices >= 100 || maxSeats >= 50) {
      openModal({
        kind: 'confirm_slide',
        title: '高配额离线许可证签发复核',
        description: `拟签发设备上限 ${maxDevices} 台、浮动槽位 ${vdiSlots} 个、并发席位 ${maxSeats} 席，确认生成离线授权文件。`,
        confirmLabel: '向右滑动确认签发许可',
        onConfirm: async () => {
          try {
            await executeIssue()
          } catch (e) {
            notify('签发离线许可证失败', formatUserError(e, '无法签发离线许可证，请核对硬件指纹与权限'), 'error')
            throw e
          }
        },
      })
      return
    }
    try {
      await executeIssue()
    } catch (e) {
      notify('签发离线许可证失败', formatUserError(e, '无法签发离线许可证，请核对硬件指纹与权限'), 'error')
    }
  }

  const handleClockGrant = async () => {
    try {
      const res = await apiFetch<{ grant_code?: string; token?: string; expires_at?: string }>(
        'POST',
        '/api/v1/ops/licenses/clock-grant',
        {
          tenant_id: targetTenantId || 'local',
          fingerprint_sha256: reqHash.trim(),
        },
        true,
      )
      const code = res.grant_code || res.token || '已下发时钟纠偏豁免'
      setClockGrantResult(code)
      notify('时钟偏移豁免已签发', '目标节点时间水位线已重置', 'success')
    } catch (err) {
      notify('签发时钟豁免失败', formatUserError(err, '无法签发时钟偏移豁免，请核对硬件指纹'), 'error')
    }
  }

  const handleDownloadLic = () => {
    if (!issuedLic) return
    const blob = new Blob([issuedLic], { type: 'text/plain;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `tone-${targetTenantId || 'local'}.lic`
    document.body.appendChild(a)
    a.click()
    a.remove()
    URL.revokeObjectURL(url)
  }

  return (
    <div data-testid="page-p5-3" className="mx-auto max-w-4xl space-y-4 rounded-2xl border border-white/[0.09] bg-[#171717] p-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-base font-semibold text-white">私有化离线许可证签发台</h1>
          <p className="text-xs text-[#9b9b9b]">选择目标机构、绑定硬件指纹并签发或推送激活离线授权文件</p>
        </div>

        <GlassButton
          size="md"
          onClick={async () => {
            try {
              const res = await apiFetch<{ fingerprint_sha256?: string; fingerprint?: string }>(
                'GET',
                '/api/v1/license/fingerprint',
                undefined,
                true,
              )
              const fp = res.fingerprint_sha256 || res.fingerprint || ''
              if (fp) setReqHash(fp)
              notify('已载入本机硬件指纹', '已完成硬件特征结构校验', 'info')
            } catch (err) {
              notify('载入硬件指纹失败', formatUserError(err, '请手工粘贴客户导出的硬件指纹摘要'), 'error')
            }
          }}
        >
          载入本机硬件指纹
        </GlassButton>
      </div>

      <div className="grid grid-cols-2 gap-4 text-xs">
        <Field className="flex flex-col gap-1.5">
          <FieldLabel className="text-[#c4c4c4]">目标授权机构</FieldLabel>
          <select
            aria-label="目标授权机构"
            value={targetTenantId}
            onChange={(e) => setTargetTenantId(e.target.value)}
            className="h-12 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-white outline-none focus:border-indigo-400"
          >
            {tenants.length === 0 ? (
              <option value="local">默认机构空间（local）</option>
            ) : (
              tenants.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}（{t.code || t.id}）
                </option>
              ))
            )}
          </select>
        </Field>

        <GlassSelect
          label="部署硬件档位"
          value={tier}
          onValueChange={(v) => setTier(v ?? 'baremetal')}
          options={[
            { value: 'baremetal', label: '物理裸金属部署' },
            { value: 'virtualized', label: '虚拟化集群部署（支持 72 小时迁移宽限）' },
          ]}
          className="w-full"
        />

        <Field className="col-span-2 flex flex-col gap-1.5">
          <FieldLabel className="text-[#c4c4c4]">客户硬件指纹摘要</FieldLabel>
          <input
            aria-label="客户硬件指纹摘要"
            value={reqHash}
            onChange={(e) => setReqHash(e.target.value)}
            className="h-11 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">授权设备池上限（台）</FieldLabel>
          <input
            aria-label="授权设备池上限"
            type="number"
            value={maxDevices}
            onChange={(e) => setMaxDevices(Number(e.target.value))}
            className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">云桌面浮动槽位数（个）</FieldLabel>
          <input
            aria-label="云桌面浮动槽位数"
            type="number"
            value={vdiSlots}
            onChange={(e) => setVdiSlots(Number(e.target.value))}
            className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">并发话务席位上限（席）</FieldLabel>
          <input
            aria-label="并发话务席位上限"
            type="number"
            value={maxSeats}
            onChange={(e) => setMaxSeats(Number(e.target.value))}
            className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 tabular-nums text-white outline-none focus:border-indigo-400"
          />
        </Field>

        <div className="flex flex-col gap-1">
          <span className="text-[#c4c4c4]">授权到期日</span>
          <GlassDateReel
            mode="date"
            aria-label="授权到期日"
            value={expiresAt}
            onValueChange={(v) => v && setExpiresAt(v)}
          />
        </div>
      </div>

      <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
        <div className="flex flex-wrap items-center gap-4">
          <CheckboxField label="授权通用标准行业包" checked={packDefault} onCheckedChange={setPackDefault} />
          <CheckboxField label="签发后推送激活同集群分支" checked={pushActivate} onCheckedChange={setPushActivate} />
        </div>
        <button
          type="button"
          onClick={() => void handleClockGrant()}
          className="text-xs text-indigo-300 hover:underline"
        >
          签发时钟偏移豁免
        </button>
      </div>

      {clockGrantResult && (
        <div className="rounded-xl border border-indigo-400/30 bg-indigo-500/10 px-3.5 py-2.5 text-xs text-indigo-100">
          时钟纠偏豁免凭证：<span className="font-mono">{clockGrantResult}</span>
        </div>
      )}

      {issuedSummary && (
        <div className="space-y-2 rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-3.5 text-xs text-emerald-100">
          <div className="flex items-center justify-between">
            <span className="font-medium">{issuedSummary}</span>
            {issuedLic && (
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={() => {
                    void navigator.clipboard?.writeText(issuedLic)
                    notify('已复制许可内容', '可直接粘贴至目标节点授权页', 'info')
                  }}
                  className="rounded border border-emerald-400/40 px-2.5 py-1 text-[11px] hover:bg-emerald-500/20"
                >
                  复制内容
                </button>
                <button
                  type="button"
                  onClick={handleDownloadLic}
                  className="rounded bg-emerald-600 px-2.5 py-1 text-[11px] font-medium text-white hover:bg-emerald-500"
                >
                  下载许可文件
                </button>
              </div>
            )}
          </div>
          {issuedLic && (
            <textarea
              readOnly
              aria-label="已签发许可文件正文"
              rows={3}
              value={issuedLic}
              className="w-full rounded-lg border border-white/[0.09] bg-white/[0.04] p-2 font-mono text-[11px] text-emerald-100 outline-none"
            />
          )}
        </div>
      )}

      <div className="flex h-10 items-center justify-end border-t border-white/[0.09] pt-3">
        <GlassActionButton
          size="md"
          material="tinted"
          className="bg-[#81ff07] font-semibold text-black"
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
