import { Field, FieldLabel } from '@ui-sdk/react/field'
import { lazy, Suspense, useCallback, useEffect, useRef, useState } from 'react'
import { SliderField, SwitchField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import {
  isVoiceEnabled,
  normalizeSourceKind,
  sourceBadgeClass,
  sourceKindLabel,
  VoicePicker,
  type VoiceItemExt,
} from '../../components/voice_picker'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { listDepts } from '../../lib/depts-api'
import { useAppStore } from '../../lib/store'
import type { DeptItem, RouteItem, TrunkItem } from '../../lib/types'

const LazyVaultPanel = lazy(() => import('../../vault/vault-panel'))

interface SpeechCfgOpt {
  id: string
  name: string
}

interface SchemaOpt {
  id: string
  title?: string
  name?: string
  code?: string
}

interface ResourceOpt {
  id: string
  name: string
}

interface TrunkExt extends TrunkItem {
  managed_by?: 'ops' | 'tenant'
  probe_status?: string
  probe_rtt_ms?: number | null
  probe_detail?: string
}

interface RouteExt extends Partial<RouteItem> {
  id: string
  code?: string
  name: string
  direction: 'inbound' | 'outbound'
  did?: string
  didOrPrefix?: string
  trunk_id?: string
  speech_id?: string
  voice_id?: string
  schema_id?: string
  group_id?: string
  system_prompt?: string
  soothing_text?: string
  auto_extract?: boolean
  max_retries?: number
  retry_delay_sec?: number
}

function parseRetriesInput(raw: string): number {
  const trimmed = raw.trim()
  if (!trimmed) return 2
  const n = Number(trimmed)
  if (!Number.isFinite(n)) return 2
  return Math.min(5, Math.max(0, Math.round(n)))
}

function parseRetryMinInput(raw: string): number {
  const trimmed = raw.trim()
  if (!trimmed) return 15
  const n = Number(trimmed)
  if (!Number.isFinite(n)) return 15
  return Math.min(1440, Math.max(1, Math.round(n)))
}

function retryDelaySecToMin(sec?: number): number {
  if (typeof sec !== 'number' || !Number.isFinite(sec) || sec <= 0) return 15
  return Math.min(1440, Math.max(1, Math.round(sec / 60)))
}

export function RoutesPage() {
  const { session, notify } = useAppStore()
  const [trunks, setTrunks] = useState<TrunkExt[]>([])
  const [routes, setRoutes] = useState<RouteExt[]>([])
  const [speechCfgs, setSpeechCfgs] = useState<SpeechCfgOpt[]>([])
  const [voices, setVoices] = useState<VoiceItemExt[]>([])
  const [schemas, setSchemas] = useState<SchemaOpt[]>([])
  const [resources, setResources] = useState<ResourceOpt[]>([])
  const [depts, setDepts] = useState<DeptItem[]>([])
  const [sipMode, setSipMode] = useState<'ops_managed' | 'tenant_self'>('tenant_self')

  const [step, setStep] = useState(1)
  const [editingRouteId, setEditingRouteId] = useState('')
  const [editingRouteCode, setEditingRouteCode] = useState('')
  const [direction, setDirection] = useState<'inbound' | 'outbound'>('inbound')
  const [did, setDid] = useState('')
  const [selectedTrunkId, setSelectedTrunkId] = useState('')
  const [selectedDeptId, setSelectedDeptId] = useState('')
  const [selectedSpeechId, setSelectedSpeechId] = useState('')
  const [selectedVoiceId, setSelectedVoiceId] = useState('')
  const [selectedSchemaId, setSelectedSchemaId] = useState('')
  const [selectedGroupId, setSelectedGroupId] = useState('')

  // Quick trunk parameters (unlocked for both onprem & cloud BYOC when tenant_self)
  const [host, setHost] = useState('')
  const [authName, setAuthName] = useState('')
  const [sipSecret, setSipSecret] = useState('')
  const [cps, setCps] = useState(10)
  const [cooldown, setCooldown] = useState(true)

  const [routePrompt, setRoutePrompt] = useState('')
  const [routeSoothing, setRouteSoothing] = useState('')
  const [autoExtract, setAutoExtract] = useState(true)
  const [maxRetriesInput, setMaxRetriesInput] = useState('2')
  const [retryDelayMinInput, setRetryDelayMinInput] = useState('15')
  const [licPayload, setLicPayload] = useState('')
  const [probeMsg, setProbeMsg] = useState('待执行语音网关信令拨测')
  const [loadError, setLoadError] = useState('')
  const [showVault, setShowVault] = useState(false)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const loadAll = useCallback(async () => {
    if (!mountedRef.current) return
    setLoadError('')
    try {
      const [trRes, rtRes, spRes, vcRes, scRes, rsRes, dpRes] = await Promise.allSettled([
        apiFetch<{ items?: TrunkExt[]; trunks?: TrunkExt[]; sip_mode?: 'ops_managed' | 'tenant_self' }>(
          'GET',
          '/api/v1/trunks',
          undefined,
          true,
        ),
        apiFetch<{ items?: RouteExt[]; routes?: RouteExt[] }>('GET', '/api/v1/routes', undefined, true),
        apiFetch<{ configs?: SpeechCfgOpt[]; items?: SpeechCfgOpt[] }>('GET', '/api/v1/speech-configs', undefined, true),
        apiFetch<{ items?: VoiceItemExt[]; voices?: VoiceItemExt[] }>('GET', '/api/v1/voices', undefined, true),
        apiFetch<{ items?: SchemaOpt[]; schemas?: SchemaOpt[] }>('GET', '/api/v1/schemas', undefined, true),
        apiFetch<{ items?: ResourceOpt[]; resources?: ResourceOpt[] }>('GET', '/api/v1/resources', undefined, true),
        listDepts(),
      ])
      if (!mountedRef.current) return

      if (trRes.status === 'fulfilled') {
        const list = trRes.value.trunks ?? trRes.value.items ?? []
        setTrunks(list)
        if (trRes.value.sip_mode) setSipMode(trRes.value.sip_mode)
        if (list.length > 0) {
          setSelectedTrunkId((prev) => prev || list[0].id)
          setHost((prev) => prev || list[0].host || '')
          setCps(list[0].cpsLimit || 10)
        }
      } else {
        setLoadError(formatUserError(trRes.reason, '中继线路加载失败，请稍后重试'))
      }

      if (rtRes.status === 'fulfilled') {
        const list = rtRes.value.routes ?? rtRes.value.items ?? []
        setRoutes(list)
        if (list.length > 0) {
          setDid((prev) => prev || list[0].did || list[0].didOrPrefix || '')
        }
      }

      if (spRes.status === 'fulfilled') {
        const list = spRes.value.configs ?? spRes.value.items ?? []
        setSpeechCfgs(list)
        if (list.length > 0) setSelectedSpeechId((prev) => prev || list[0].id)
      }

      if (vcRes.status === 'fulfilled') {
        const list = (vcRes.value.voices ?? vcRes.value.items ?? []).filter(isVoiceEnabled)
        setVoices(list)
        if (list.length > 0) setSelectedVoiceId((prev) => prev || list[0].id)
      }

      if (scRes.status === 'fulfilled') {
        const list = scRes.value.schemas ?? scRes.value.items ?? []
        setSchemas(list)
      }

      if (rsRes.status === 'fulfilled') {
        const list = rsRes.value.resources ?? rsRes.value.items ?? []
        setResources(list)
      }

      if (dpRes.status === 'fulfilled') {
        setDepts(dpRes.value)
      }
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '加载线路与路由装配数据失败，请稍后重试'))
      }
    }
  }, [])

  useEffect(() => {
    void loadAll()
  }, [loadAll])

  const selectedTrunk = trunks.find((t) => t.id === selectedTrunkId) ?? trunks[0]

  const runProbe = async () => {
    try {
      let trunkId = selectedTrunk?.id ?? ''
      if (sipMode !== 'ops_managed' && host.trim()) {
        const payload: Record<string, unknown> = {
          name: selectedTrunk?.name || '机构自持语音中继',
          mode: session?.edition === 'cloud' ? 'byoc_tls' : 'static',
          host: host.trim(),
          port: selectedTrunk?.port || (session?.edition === 'cloud' ? 5061 : 5060),
          transport: session?.edition === 'cloud' ? 'tls' : 'udp',
          auth_user: authName.trim(),
          cps_limit: cps,
          null_cool_sec: cooldown ? 300 : 0,
          enabled: true,
        }
        if (sipSecret.trim()) {
          payload.secret = sipSecret.trim()
        }
        if (trunkId && selectedTrunk?.managed_by !== 'ops') {
          await apiFetch('PATCH', `/api/v1/trunks/${encodeURIComponent(trunkId)}`, payload, true)
        } else {
          const created = await apiFetch<{ id?: string; trunk?: { id?: string } }>('POST', '/api/v1/trunks', payload, true)
          trunkId = created.id || created.trunk?.id || trunkId
          if (trunkId) setSelectedTrunkId(trunkId)
        }
        setSipSecret('')
      }

      if (!trunkId) {
        notify('请先选择或填写语音线路', '可在下方展开线路金库新增静态直连或反向注册网关', 'error')
        return
      }

      const probe = await apiFetch<{
        ok?: boolean
        probe_status?: string
        probe_rtt_ms?: number
        rtt_ms?: number
        probe_detail?: string
        detail?: string
      }>('POST', `/api/v1/trunks/${encodeURIComponent(trunkId)}/test`, {}, true)

      const rtt = probe.probe_rtt_ms ?? probe.rtt_ms
      const detail = probe.probe_detail || probe.detail || (rtt !== undefined ? `往返耗时 ${rtt} 毫秒` : '探测完成')
      setProbeMsg(`步骤 ${step} 拨测结果：${detail}`)
      notify(probe.ok === false ? '线路信令拨测异常' : '线路信令拨测通过', detail, probe.ok === false ? 'error' : 'success')
      await loadAll()
    } catch (err) {
      const msg = formatUserError(err, '语音网关信令拨测未通过，请核对地址、端口与密钥')
      setProbeMsg(`步骤 ${step} 异常：${msg}`)
      notify('线路拨测失败', msg, 'error')
    }
  }

  const selectRouteForEdit = (r: RouteExt) => {
    setEditingRouteId(r.id)
    setEditingRouteCode(r.code ?? '')
    setDirection(r.direction === 'outbound' ? 'outbound' : 'inbound')
    setDid(r.did ?? r.didOrPrefix ?? '')
    setSelectedTrunkId(r.trunk_id ?? r.trunkId ?? '')
    setSelectedDeptId(r.dept_id ?? '')
    setSelectedSpeechId(r.speech_id ?? r.speechCfgId ?? '')
    setSelectedVoiceId(r.voice_id ?? r.voiceId ?? '')
    setSelectedSchemaId(r.schema_id ?? r.schemaId ?? '')
    setSelectedGroupId(r.group_id ?? '')
    setRoutePrompt(r.system_prompt ?? '')
    setRouteSoothing(r.soothing_text ?? '')
    setAutoExtract(r.auto_extract !== false)
    setMaxRetriesInput(
      typeof r.max_retries === 'number' && Number.isFinite(r.max_retries)
        ? String(Math.min(5, Math.max(0, Math.round(r.max_retries))))
        : '2',
    )
    setRetryDelayMinInput(String(retryDelaySecToMin(r.retry_delay_sec)))
  }

  const resetRouteEditor = () => {
    setEditingRouteId('')
    setEditingRouteCode('')
    setDid('')
    setSelectedDeptId('')
    setRoutePrompt('')
    setRouteSoothing('')
    setAutoExtract(true)
    setMaxRetriesInput('2')
    setRetryDelayMinInput('15')
  }

  const activateRoute = async () => {
    if (!did.trim()) {
      notify('请填写主叫或呼入号码', '用于匹配呼入来电或外呼主叫路由', 'error')
      return
    }
    if (!selectedTrunkId) {
      notify('请选择有效中继线路', '请先在左侧或线路金库中完成语音线路接入', 'error')
      return
    }
    try {
      const payload: Record<string, unknown> = {
        code: editingRouteCode || `rte_${direction}_${Date.now().toString(36)}`,
        name: `${direction === 'inbound' ? '呼入' : '外呼'}路由 ${did.trim()}`,
        direction,
        did: did.trim(),
        trunk_id: selectedTrunkId,
        system_prompt: routePrompt.trim(),
        soothing_text: routeSoothing.trim(),
        auto_extract: autoExtract,
        enabled: true,
      }
      if (editingRouteId) payload.id = editingRouteId
      if (selectedDeptId) payload.dept_id = selectedDeptId
      if (selectedSpeechId) payload.speech_id = selectedSpeechId
      if (selectedVoiceId) payload.voice_id = selectedVoiceId
      if (selectedSchemaId) payload.schema_id = selectedSchemaId
      if (selectedGroupId) payload.group_id = selectedGroupId
      if (direction === 'outbound') {
        payload.max_retries = parseRetriesInput(maxRetriesInput)
        payload.retry_delay_sec = parseRetryMinInput(retryDelayMinInput) * 60
      }

      await apiFetch('POST', '/api/v1/routes', payload, true)
      notify(
        editingRouteId ? '路由配置已更新生效' : '线路与路由已激活上线',
        `${did.trim()} 已完成真实资源装配并生效`,
        'success',
      )
      await loadAll()
    } catch (err) {
      notify('路由激活失败', formatUserError(err, '路由保存未通过，请核对线路与绑定参数'), 'error')
    }
  }

  return (
    <div data-testid="page-p4-2" className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 className="text-base font-semibold text-white">线路向导与路由编排</h1>
          <p className="text-xs text-[#9b9b9b]">
            {session?.edition === 'onprem'
              ? '私有化内网语音网关接入、反向注册、路由编排与离线许可证管理'
              : '自持加密专线与平台托管线路统一路由编排'}
          </p>
        </div>
        <div className="flex items-center gap-2 text-xs text-[#c4c4c4]">
          <button
            type="button"
            onClick={() => setShowVault((v) => !v)}
            className="rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-1 text-[#c4c4c4] hover:brightness-105/25"
          >
            {showVault ? '收起语音线路金库' : '展开语音线路与算力金库'}
          </button>
          {[1, 2, 3, 4].map((n) => (
            <span
              key={n}
              className={`rounded-full px-3 py-1 ${
                step === n ? 'bg-[#81ff07] font-semibold text-black' : step > n ? 'bg-emerald-600/30 text-emerald-200' : 'bg-white/[0.06] text-[#9b9b9b]'
              }`}
            >
              步骤 {n}
            </span>
          ))}
        </div>
      </div>

      {sipMode === 'ops_managed' && (
        <div
          role="status"
          className="rounded-xl border border-amber-400/40 bg-amber-500/15 px-4 py-2.5 text-xs text-amber-100"
        >
          当前机构的语音中继处于「平台统一托管」模式，可直接选用平台分配线路编排业务路由；如需自建中继网关请联系平台总管开放权限。
        </div>
      )}

      {showVault && (
        <Suspense
          fallback={
            <div className="rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs text-[#9b9b9b]">
              正在加载机构线路金库...
            </div>
          }
        >
          <LazyVaultPanel initialTab="trunks" onUpdated={() => void loadAll()} />
        </Suspense>
      )}

      <div className="grid grid-cols-12 gap-4">
        <aside className="col-span-4 space-y-2 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
          <div className="font-semibold text-white">中继与路由列表</div>
          {trunks.length === 0 && routes.length === 0 && (
            <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-3 text-[#9b9b9b]">
              {loadError || '暂无已配置中继与路由，可在右侧或线路金库中完成接入'}
            </div>
          )}
          {trunks.map((t) => (
            <button
              key={t.id}
              type="button"
              onClick={() => {
                setSelectedTrunkId(t.id)
                if (t.managed_by !== 'ops') setHost(t.host || '')
              }}
              className={`w-full rounded-xl border p-3 text-left ${
                selectedTrunkId === t.id
                  ? 'border-sky-400/60 bg-[#81ff07]/10'
                  : 'border-white/[0.09] bg-white/[0.03] hover:bg-white/[0.06]'
              }`}
            >
              <div className="flex items-center justify-between font-medium text-white">
                <span>{t.name}</span>
                <span className="text-emerald-300">
                  {t.probe_status === 'ok' || t.status === 'online' ? '在线' : t.probe_status || '待拨测'}
                </span>
              </div>
              <div className="mt-1 font-mono text-[11px] text-[#c4c4c4]">
                {t.managed_by === 'ops'
                  ? '平台托管中继 · 地址已保护'
                  : `${t.host || '反向注册'}:${t.port || 5060}${
                      typeof (t.probe_rtt_ms ?? t.rttMs) === 'number' ? ` · 延迟 ${t.probe_rtt_ms ?? t.rttMs}ms` : ''
                    }`}
              </div>
            </button>
          ))}
          {routes.map((r) => {
            const boundVoiceId = r.voice_id ?? r.voiceId ?? ''
            const boundVoice = voices.find((v) => v.id === boundVoiceId)
            const boundDept = r.dept_id ? depts.find((d) => d.id === r.dept_id) : undefined
            const isEditing = editingRouteId === r.id
            return (
              <button
                key={r.id}
                type="button"
                onClick={() => selectRouteForEdit(r)}
                className={`w-full rounded-xl border p-3 text-left transition ${
                  isEditing
                    ? 'border-emerald-400/60 bg-emerald-500/15'
                    : 'border-white/[0.09] bg-white/[0.03] hover:bg-white/[0.06]'
                }`}
              >
                <div className="flex items-center justify-between gap-2">
                  <span className="truncate font-medium text-white">{r.name}</span>
                  <span className="shrink-0 text-[10px] text-[#81ff07]">{isEditing ? '编辑中' : '点击编辑'}</span>
                </div>
                <div className="mt-1 font-mono text-[11px] text-[#9b9b9b]">
                  {r.direction === 'inbound' ? '呼入' : '外呼'} · {r.did ?? r.didOrPrefix}
                </div>
                {boundDept && (
                  <div className="mt-1 text-[11px] text-[#c4c4c4]">
                    归属部门：{boundDept.name}（{boundDept.seat_name || '值班专员'}）
                  </div>
                )}
                {r.direction === 'outbound' && (
                  <div className="mt-1 text-[11px] text-[#9b9b9b]">
                    未接自动重拨 {typeof r.max_retries === 'number' ? r.max_retries : 2} 次 · 间隔{' '}
                    {retryDelaySecToMin(r.retry_delay_sec)} 分钟
                  </div>
                )}
                {boundVoice && (
                  <div className="mt-1.5 flex items-center gap-1.5 text-[10px]">
                    <span
                      className={`rounded-full border px-1.5 py-0.5 ${sourceBadgeClass(normalizeSourceKind(boundVoice))}`}
                    >
                      {sourceKindLabel(normalizeSourceKind(boundVoice))}
                    </span>
                    <span className="truncate text-[#c4c4c4]">{boundVoice.name}</span>
                  </div>
                )}
              </button>
            )
          })}

          {session?.edition === 'onprem' && session.role !== 'agent' && (
            <div className="mt-4 space-y-2 rounded-xl border border-amber-400/30 bg-amber-500/10 p-3">
              <div className="font-semibold text-amber-200">私有化离线许可证</div>
              <div className="text-[11px] text-[#c4c4c4]">
                授权级别 {session.licenseLevel} · 剩余 {session.licenseDaysLeft} 天
              </div>
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[11px] text-[#c4c4c4]">离线许可证载荷</FieldLabel>
                <input
                  aria-label="离线许可证载荷"
                  value={licPayload}
                  onChange={(e) => setLicPayload(e.target.value)}
                  className="h-8 rounded-lg border border-white/[0.09] bg-black/30 px-2 text-[11px] text-white outline-none focus:border-amber-400"
                />
              </Field>
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={async () => {
                    try {
                      await apiFetch('GET', '/api/v1/license/status', undefined, true)
                      notify('硬件指纹信息已获取', '可上传至总部签发台生成正式商业许可', 'success')
                    } catch (err) {
                      notify('获取许可证状态失败', formatUserError(err, '无法查询许可证状态'), 'error')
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
                      notify('缺少许可证内容', '请先粘贴已签名的商业许可证文本', 'error')
                      return
                    }
                    try {
                      await apiFetch('POST', '/api/v1/license/import', { lic_base64: encoded }, true)
                      setLicPayload('')
                      notify('许可证热加载成功', '在途通话不受影响', 'success')
                    } catch (err) {
                      notify('许可证导入失败', formatUserError(err, '许可证签名或硬件指纹核验未通过'), 'error')
                    }
                  }}
                  className="rounded-lg bg-amber-600 px-2.5 py-1 text-[11px] text-white"
                >
                  热导入许可
                </button>
              </div>
            </div>
          )}
        </aside>

        <section className="col-span-8 flex flex-col justify-between gap-4 rounded-2xl border border-white/[0.09] bg-[#171717] p-5">
          {editingRouteId && (
            <div className="flex items-center justify-between rounded-xl border border-emerald-400/35 bg-emerald-500/10 px-3.5 py-2 text-xs text-emerald-100">
              <span>正在编辑已上线路由（{did || editingRouteCode || editingRouteId}），可直接切换合成音色并保存</span>
              <button
                type="button"
                onClick={resetRouteEditor}
                className="rounded-lg border border-white/[0.16] bg-white/10 px-2.5 py-1 text-[11px] text-white hover:bg-white/20"
              >
                切换为新建路由
              </button>
            </div>
          )}
          <div className="grid grid-cols-2 gap-4 text-xs">
            <GlassSelect
              label="路由方向"
              value={direction}
              onValueChange={(v) => setDirection((v as 'inbound' | 'outbound') ?? 'inbound')}
              options={[
                { value: 'inbound', label: '呼入总机路由' },
                { value: 'outbound', label: '外呼业务路由' },
              ]}
              className="w-full"
            />

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">主叫或呼入号码</FieldLabel>
              <input
                aria-label="主叫或呼入号码"
                value={did}
                onChange={(e) => setDid(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">绑定语音中继线路</FieldLabel>
              <select
                aria-label="绑定语音中继线路"
                value={selectedTrunkId}
                onChange={(e) => setSelectedTrunkId(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="">请选择已纳管线路</option>
                {trunks.map((t) => (
                  <option key={t.id} value={t.id}>
                    {t.name}
                  </option>
                ))}
              </select>
            </Field>

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">归属部门</FieldLabel>
              <select
                aria-label="归属部门"
                value={selectedDeptId}
                onChange={(e) => setSelectedDeptId(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="">默认总台部门</option>
                {depts.map((d) => (
                  <option key={d.id} value={d.id}>
                    {d.name}（{d.seat_name || '值班专员'}）
                  </option>
                ))}
              </select>
            </Field>

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">绑定语音人设</FieldLabel>
              <select
                aria-label="绑定语音人设"
                value={selectedSpeechId}
                onChange={(e) => setSelectedSpeechId(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="">使用机构默认人设</option>
                {speechCfgs.map((c) => (
                  <option key={c.id} value={c.id}>
                    {c.name}
                  </option>
                ))}
              </select>
            </Field>

            <VoicePicker
              className="col-span-2"
              label="绑定合成音色"
              emptyLabel="使用默认标准音色"
              value={selectedVoiceId}
              onChange={setSelectedVoiceId}
              voices={voices}
              onVoicesChanged={setVoices}
              allowQuickAdopt
            />

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">绑定采集表单（选填）</FieldLabel>
              <select
                aria-label="绑定采集表单"
                value={selectedSchemaId}
                onChange={(e) => setSelectedSchemaId(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="">暂不绑定采集表单</option>
                {schemas.map((s) => (
                  <option key={s.id} value={s.id}>
                    {s.title || s.name || s.code || s.id}
                  </option>
                ))}
              </select>
            </Field>

            <Field className="col-span-2 flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">转人工接管技能组（选填）</FieldLabel>
              <select
                aria-label="转人工接管技能组"
                value={selectedGroupId}
                onChange={(e) => setSelectedGroupId(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="">暂不指定专属转人工组</option>
                {resources.map((r) => (
                  <option key={r.id} value={r.id}>
                    {r.name}
                  </option>
                ))}
              </select>
            </Field>

            {sipMode !== 'ops_managed' && (
              <>
                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-[#c4c4c4]">语音网关地址（快速更新当前自配线路）</FieldLabel>
                  <input
                    aria-label="语音网关地址"
                    value={host}
                    onChange={(e) => setHost(e.target.value)}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-[#c4c4c4]">SIP 鉴权账号</FieldLabel>
                  <input
                    aria-label="SIP 鉴权账号"
                    value={authName}
                    onChange={(e) => setAuthName(e.target.value)}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                <Field className="col-span-2 flex flex-col gap-1.5">
                  <FieldLabel className="text-[#c4c4c4]">SIP 注册密钥（修改主机地址时须重新输入）</FieldLabel>
                  <input
                    aria-label="SIP 注册密钥"
                    type="password"
                    autoComplete="new-password"
                    value={sipSecret}
                    onChange={(e) => setSipSecret(e.target.value)}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>
              </>
            )}

            <Field className="col-span-2 flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">路由专属系统人设覆盖（选填）</FieldLabel>
              <input
                aria-label="路由专属系统人设覆盖"
                value={routePrompt}
                onChange={(e) => setRoutePrompt(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <Field className="flex flex-col gap-1.5">
              <FieldLabel className="text-[#c4c4c4]">路由专属安抚话术（选填）</FieldLabel>
              <input
                aria-label="路由专属安抚话术"
                value={routeSoothing}
                onChange={(e) => setRouteSoothing(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <div className="flex items-end pb-1">
              <SwitchField label="挂机自动提取客户原声线索" checked={autoExtract} onCheckedChange={setAutoExtract} />
            </div>

            {direction === 'outbound' && (
              <>
                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-[#c4c4c4]">未接通自动重拨次数（0 至 5 次）</FieldLabel>
                  <input
                    aria-label="未接通自动重拨次数"
                    type="number"
                    min={0}
                    max={5}
                    step={1}
                    value={maxRetriesInput}
                    onChange={(e) => setMaxRetriesInput(e.target.value)}
                    onBlur={() => setMaxRetriesInput(String(parseRetriesInput(maxRetriesInput)))}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-[#c4c4c4]">重拨间隔（分钟）</FieldLabel>
                  <input
                    aria-label="重拨间隔（分钟）"
                    type="number"
                    min={1}
                    max={1440}
                    step={1}
                    value={retryDelayMinInput}
                    onChange={(e) => setRetryDelayMinInput(e.target.value)}
                    onBlur={() => setRetryDelayMinInput(String(parseRetryMinInput(retryDelayMinInput)))}
                    className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3.5 font-mono text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>
              </>
            )}

            <div className="col-span-2 grid grid-cols-2 items-center gap-4 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
              <SliderField label="每秒并发速率上限" value={cps} min={1} max={50} onValueChange={setCps} />
              <SwitchField label="空号自动冷却保护" checked={cooldown} onCheckedChange={setCooldown} />
            </div>

            <div className="col-span-2 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 py-2 text-emerald-300">
              {probeMsg}
            </div>
          </div>

          <div className="flex items-center justify-between border-t border-white/[0.09] pt-3">
            <GlassButtonGroup size="md">
              <GlassButtonGroupItem onClick={() => setStep((s) => Math.max(1, s - 1))}>
                上一步
              </GlassButtonGroupItem>
              <GlassButtonGroupItem onClick={() => setStep((s) => Math.min(4, s + 1))}>
                下一步
              </GlassButtonGroupItem>
              <GlassButtonGroupItem onClick={() => void runProbe()}>
                信令拨测
              </GlassButtonGroupItem>
            </GlassButtonGroup>

            <GlassActionButton
              size="md"
              material="tinted"
              className="bg-emerald-600 text-white"
              pendingLabel={editingRouteId ? '保存中' : '上线中'}
              successLabel={editingRouteId ? '已保存' : '已上线'}
              resetAfter={1200}
              onAction={activateRoute}
            >
              {editingRouteId ? '保存路由修改' : '激活上线'}
            </GlassActionButton>
          </div>
        </section>
      </div>
    </div>
  )
}
