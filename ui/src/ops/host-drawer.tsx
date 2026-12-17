import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useRef, useState } from 'react'
import { SwitchField } from '../components/controls-gate'
import { formatUserError } from '../err/biz-err'
import { apiFetch } from '../lib/bridge'
import { useAppStore } from '../lib/store'

export interface HostDrawerProps {
  tenantId: string
  tenantName: string
  sipMode: 'ops_managed' | 'tenant_self'
  modelMode: 'ops_managed' | 'tenant_self'
  allowGlobalFallback: boolean
  onClose: () => void
  onUpdated: (next: {
    sipMode: 'ops_managed' | 'tenant_self'
    modelMode: 'ops_managed' | 'tenant_self'
    allowGlobalFallback: boolean
  }) => void
}

interface OpsTrunkRow {
  id: string
  name: string
  mode: string
  host: string
  port: number
  transport: string
  managed_by?: string
  has_secret?: boolean
  secret_hint?: string
  probe_status?: string
  probe_rtt_ms?: number
  reg_source_addr?: string
  enabled?: boolean
}

interface OpsCredRow {
  id: string
  category: string
  protocol: string
  name: string
  base_url: string
  model_name: string
  auth_scheme: string
  managed_by?: string
  has_secret?: boolean
  secret_hint?: string
  priority?: number
  is_default?: boolean
  enabled?: boolean
  probe_status?: string
  probe_rtt_ms?: number
}

const CAT_LABEL: Record<string, string> = {
  chat: '对话模型',
  realtime: '实时语音',
  asr: '语音识别',
  tts: '语音合成',
}

const PROTOCOL_LABEL: Record<string, string> = {
  openai_compat: '标准兼容接口',
  anthropic_compat: '对话扩展接口',
  strata_local: '本地推理引擎',
  doubao_rt: '豆包实时语音',
  bailian_rt: '百炼实时语音',
  moss_live: 'MOSS 实时语音',
  minimax_tts: 'MiniMax 云端语音',
  local_asr: '本地语音识别',
  local_tts: '本地语音合成',
  local_qwen3: '本地千问语音',
  local_moss: '本地开源语音',
  local_ming: '蚂蚁百灵本地轻量语音',
  local_voxcpm: 'VoxCPM2 本地高保真语音',
  openai_tts: '标准兼容语音服务',
}

const TRUNK_MODE_LABEL: Record<string, string> = {
  static: '静态中继地址',
  byoc_tls: '加密专线接入',
  platform_pool: '平台共享号池',
  reverse_reg: '动态网关反向注册',
}

function probeHealthText(status?: string, rttMs?: number): string {
  const s = (status || '').toLowerCase()
  const base =
    s === 'ok' || s === 'online'
      ? '连通正常'
      : s === 'registered'
        ? '已在线注册'
        : s === 'degraded' || s === 'warn'
          ? '延迟偏高'
          : s === 'failed' || s === 'error' || s === 'offline'
            ? '连接异常'
            : '未拨测'
  if (typeof rttMs === 'number' && Number.isFinite(rttMs) && rttMs > 0) {
    return `${base} · ${Math.round(rttMs)} 毫秒`
  }
  return base
}

function probeHealthClass(status?: string): string {
  const s = (status || '').toLowerCase()
  if (s === 'ok' || s === 'online' || s === 'registered') {
    return 'border-emerald-400/35 bg-emerald-500/15 text-emerald-200'
  }
  if (s === 'degraded' || s === 'warn') {
    return 'border-amber-400/35 bg-amber-500/15 text-amber-200'
  }
  if (s === 'failed' || s === 'error' || s === 'offline') {
    return 'border-rose-400/35 bg-rose-500/15 text-rose-200'
  }
  return 'border-white/[0.16] bg-white/[0.05] text-[#c4c4c4]'
}

export function HostDrawer({
  tenantId,
  tenantName,
  sipMode: initSipMode,
  modelMode: initModelMode,
  allowGlobalFallback: initFallback,
  onClose,
  onUpdated,
}: HostDrawerProps) {
  const { notify } = useAppStore()
  const [drawerTab, setDrawerTab] = useState<'locks' | 'trunks' | 'creds'>('locks')
  const [sipMode, setSipMode] = useState<'ops_managed' | 'tenant_self'>(initSipMode)
  const [modelMode, setModelMode] = useState<'ops_managed' | 'tenant_self'>(initModelMode)
  const [allowFallback, setAllowFallback] = useState<boolean>(initFallback)
  const [errMsg, setErrMsg] = useState('')
  const [busy, setBusy] = useState(false)

  // Trunks state
  const [trunks, setTrunks] = useState<OpsTrunkRow[]>([])
  const [trunkName, setTrunkName] = useState('')
  const [trunkMode, setTrunkMode] = useState('static')
  const [trunkHost, setTrunkHost] = useState('')
  const [trunkPort, setTrunkPort] = useState('5060')
  const [trunkTransport, setTrunkTransport] = useState('udp')
  const [trunkAuthUser, setTrunkAuthUser] = useState('')
  const [trunkSecret, setTrunkSecret] = useState('')

  // Creds state
  const [creds, setCreds] = useState<OpsCredRow[]>([])
  const [credCategory, setCredCategory] = useState<'chat' | 'realtime' | 'asr' | 'tts'>('chat')
  const [credProtocol, setCredProtocol] = useState('openai_compat')
  const [credName, setCredName] = useState('')
  const [credBaseUrl, setCredBaseUrl] = useState('')
  const [credModel, setCredModel] = useState('')
  const [credScheme, setCredScheme] = useState<'bearer' | 'none' | 'header'>('bearer')
  const [credSecret, setCredSecret] = useState('')
  const [testingDraft, setTestingDraft] = useState(false)
  const [draftProbe, setDraftProbe] = useState<{ status: string; ms: number; detail: string } | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const loadAssets = useCallback(async () => {
    setErrMsg('')
    try {
      const [tRes, cRes] = await Promise.all([
        apiFetch<{ items?: OpsTrunkRow[]; trunks?: OpsTrunkRow[] }>(
          'GET',
          `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/trunks`,
          undefined,
          true,
        ),
        apiFetch<{ items?: OpsCredRow[]; creds?: OpsCredRow[] }>(
          'GET',
          `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/creds`,
          undefined,
          true,
        ),
      ])
      if (!mountedRef.current) return
      setTrunks(tRes.items ?? tRes.trunks ?? [])
      setCreds(cRes.items ?? cRes.creds ?? [])
    } catch (err) {
      if (mountedRef.current) {
        setErrMsg(formatUserError(err, '加载租户托管线路与模型凭据失败'))
      }
    }
  }, [tenantId])

  useEffect(() => {
    void loadAssets()
  }, [loadAssets])

  const handleSaveLocks = async () => {
    setErrMsg('')
    setBusy(true)
    try {
      await apiFetch(
        'PATCH',
        `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}`,
        {
          sip_mode: sipMode,
          model_mode: modelMode,
          allow_global_fallback: allowFallback,
        },
        true,
      )
      onUpdated({ sipMode, modelMode, allowGlobalFallback: allowFallback })
      notify('托管治理锁已更新', `${tenantName} 的线路与模型治理策略已生效`, 'success')
    } catch (err) {
      setErrMsg(formatUserError(err, '更新托管治理策略失败，请确认已配置有效托管资源'))
    } finally {
      setBusy(false)
    }
  }

  const handleCreateTrunk = async () => {
    setErrMsg('')
    if (!trunkName.trim()) {
      setErrMsg('请填写托管线路名称')
      return
    }
    if (trunkMode !== 'reverse_reg' && !trunkHost.trim()) {
      setErrMsg('静态或专线模式必须填写语音网关主机地址')
      return
    }
    setBusy(true)
    try {
      await apiFetch(
        'POST',
        `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/trunks`,
        {
          name: trunkName.trim(),
          mode: trunkMode,
          host: trunkHost.trim(),
          port: Number(trunkPort) || 5060,
          transport: trunkTransport,
          auth_user: trunkAuthUser.trim() || undefined,
          secret: trunkSecret.trim() || undefined,
          enabled: true,
        },
        true,
      )
      setTrunkName('')
      setTrunkHost('')
      setTrunkAuthUser('')
      setTrunkSecret('')
      await loadAssets()
      notify('已保存平台托管线路', '密钥已加密封装且永不明文回显', 'success')
    } catch (err) {
      setErrMsg(formatUserError(err, '保存平台托管线路失败'))
    } finally {
      setBusy(false)
    }
  }

  const handleDeleteTrunk = async (id: string) => {
    setErrMsg('')
    try {
      await apiFetch(
        'DELETE',
        `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/trunks/${encodeURIComponent(id)}`,
        undefined,
        true,
      )
      await loadAssets()
      notify('已移除托管线路', '该线路已从平台托管池移除', 'info')
    } catch (err) {
      setErrMsg(formatUserError(err, '移除托管线路失败'))
    }
  }

  const handleCreateCred = async () => {
    setErrMsg('')
    if (!credName.trim() || !credBaseUrl.trim()) {
      setErrMsg('请填写通道名称与服务访问地址')
      return
    }
    if (credScheme !== 'none' && !credSecret.trim()) {
      setErrMsg('需鉴权的通道必须填写访问密钥')
      return
    }
    setBusy(true)
    try {
      await apiFetch(
        'POST',
        `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/creds`,
        {
          category: credCategory,
          protocol: credProtocol,
          name: credName.trim(),
          base_url: credBaseUrl.trim(),
          model_name: credModel.trim(),
          auth_scheme: credScheme,
          secret: credScheme === 'none' ? undefined : credSecret.trim(),
          is_default: true,
          enabled: true,
        },
        true,
      )
      setCredName('')
      setCredBaseUrl('')
      setCredModel('')
      setCredSecret('')
      await loadAssets()
      notify('已保存平台托管模型凭据', '凭据已使用租户独立加密封装并热生效', 'success')
    } catch (err) {
      setErrMsg(formatUserError(err, '保存平台托管模型凭据失败'))
    } finally {
      setBusy(false)
    }
  }

  const handleTestDraftCred = async () => {
    setErrMsg('')
    if (!credBaseUrl.trim()) {
      setErrMsg('请先填写服务访问地址再测试连通性')
      return
    }
    setTestingDraft(true)
    try {
      const res = await apiFetch<{
        ok?: boolean
        status?: string
        rtt_ms?: number
        first_token_ms?: number
        detail?: string
      }>(
        'POST',
        '/api/v1/providers/test',
        {
          category: credCategory,
          protocol: credProtocol,
          base_url: credBaseUrl.trim(),
          model_name: credModel.trim(),
          auth_scheme: credScheme,
          secret: credScheme === 'none' ? undefined : credSecret.trim() || undefined,
        },
        true,
      )
      const ms = res.first_token_ms ?? res.rtt_ms ?? 0
      const ok = res.ok !== false
      const status = res.status || (ok ? (ms > 400 ? 'degraded' : 'ok') : 'failed')
      setDraftProbe({
        status,
        ms,
        detail: res.detail || (ok ? `首包响应 ${ms} 毫秒` : '连通探测未通过'),
      })
      notify(ok ? '托管通道测速通过' : '托管通道测速异常', res.detail || `首包耗时 ${ms} 毫秒`, ok ? 'success' : 'error')
    } catch (err) {
      setErrMsg(formatUserError(err, '托管通道连通性探测失败，请核对地址与密钥'))
    } finally {
      setTestingDraft(false)
    }
  }

  const handleDeleteCred = async (id: string) => {
    setErrMsg('')
    try {
      await apiFetch(
        'DELETE',
        `/api/v1/ops/tenants/${encodeURIComponent(tenantId)}/creds/${encodeURIComponent(id)}`,
        undefined,
        true,
      )
      await loadAssets()
      notify('已移除托管模型凭据', '该凭据已从平台托管槽位移除', 'info')
    } catch (err) {
      setErrMsg(formatUserError(err, '移除托管模型凭据失败'))
    }
  }

  return (
    <div
      data-testid="ops-host-drawer"
      className="fixed inset-0 z-40 flex justify-end bg-white/[0.04] backdrop-blur-sm"
    >
      <div className="flex h-full w-full max-w-2xl flex-col border-l border-white/[0.16] bg-[#171717]/95 text-xs shadow-2xl">
        <div className="flex items-center justify-between border-b border-white/[0.09] px-5 py-4">
          <div>
            <h2 className="text-base font-semibold text-white">线路与模型托管配置：{tenantName}</h2>
            <p className="text-[11px] text-[#9b9b9b]">独立设定双域托管锁，并管理只写不回显的专属加密金库凭据</p>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-white/[0.16] px-3 py-1.5 text-[#c4c4c4] hover:bg-white/[0.08]"
          >
            关闭抽屉
          </button>
        </div>

        <div className="flex gap-2 border-b border-white/[0.09] bg-[#0a0a0a]/50 px-5 py-2.5">
          {(
            [
              ['locks', '双域治理锁'],
              ['trunks', `托管语音线路（${trunks.length}）`],
              ['creds', `托管模型凭据（${creds.length}）`],
            ] as const
          ).map(([k, label]) => (
            <button
              key={k}
              type="button"
              onClick={() => {
                setErrMsg('')
                setDrawerTab(k)
              }}
              className={`rounded-full px-3.5 py-1.5 font-medium ${
                drawerTab === k ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.05] text-[#c4c4c4] hover:bg-white/[0.1]'
              }`}
            >
              {label}
            </button>
          ))}
        </div>

        <div className="flex-1 space-y-4 overflow-y-auto px-5 py-4">
          {errMsg && (
            <div role="alert" className="rounded-xl border border-rose-500/30 bg-rose-500/10 p-3 text-rose-200">
              {errMsg}
            </div>
          )}

          {drawerTab === 'locks' && (
            <div className="space-y-4">
              <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-4">
                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-white/85">语音线路控制权</FieldLabel>
                  <select
                    aria-label="语音线路控制权"
                    value={sipMode}
                    onChange={(e) => setSipMode(e.target.value as 'ops_managed' | 'tenant_self')}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  >
                    <option value="tenant_self">机构自主配置（租户自配优先，平台托管作为备选）</option>
                    <option value="ops_managed">平台强托管（租户子后台线路控件只读锁定）</option>
                  </select>
                </Field>

                <Field className="flex flex-col gap-1.5">
                  <FieldLabel className="text-white/85">模型与语音引擎控制权</FieldLabel>
                  <select
                    aria-label="模型与语音引擎控制权"
                    value={modelMode}
                    onChange={(e) => setModelMode(e.target.value as 'ops_managed' | 'tenant_self')}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  >
                    <option value="tenant_self">机构自主配置（租户自配优先，平台托管作为备选）</option>
                    <option value="ops_managed">平台强托管（租户子后台模型控件只读锁定）</option>
                  </select>
                </Field>

                <SwitchField
                  label="专属资源为空时允许自动回退平台全局托底池"
                  checked={allowFallback}
                  onCheckedChange={setAllowFallback}
                />

                <div className="flex justify-end pt-2">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleSaveLocks()}
                    className="rounded-lg bg-[#81ff07] px-4 py-2 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                  >
                    {busy ? '保存中...' : '保存治理锁配置'}
                  </button>
                </div>
              </div>
            </div>
          )}

          {drawerTab === 'trunks' && (
            <div className="space-y-4">
              <div className="space-y-2">
                {trunks.length === 0 ? (
                  <div className="rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4 text-[#9b9b9b]">
                    该租户暂无平台托管语音线路
                  </div>
                ) : (
                  trunks.map((t) => (
                    <div
                      key={t.id}
                      className="flex items-center justify-between rounded-xl border border-white/[0.09] bg-white/[0.04] p-3"
                    >
                      <div className="space-y-0.5">
                        <div className="font-medium text-white">
                          {t.name} · {t.host ? `${t.host}:${t.port}` : t.reg_source_addr || '等待反向注册'}
                        </div>
                        <div className="text-[11px] text-[#9b9b9b]">
                          模式 {TRUNK_MODE_LABEL[t.mode] ?? '标准接入'} · 密钥 {t.has_secret ? t.secret_hint || '已加密存储' : '未配置'} · 拨测{' '}
                          {probeHealthText(t.probe_status, t.probe_rtt_ms)}
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={() => void handleDeleteTrunk(t.id)}
                        className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-rose-200 hover:bg-rose-500/20"
                      >
                        移除
                      </button>
                    </div>
                  ))
                )}
              </div>

              <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-4">
                <div className="font-semibold text-white">新增平台托管语音线路</div>
                <div className="grid grid-cols-2 gap-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">线路名称</FieldLabel>
                    <input
                      aria-label="线路名称"
                      value={trunkName}
                      onChange={(e) => setTrunkName(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">接入模式</FieldLabel>
                    <select
                      aria-label="接入模式"
                      value={trunkMode}
                      onChange={(e) => setTrunkMode(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    >
                      <option value="static">静态中继地址</option>
                      <option value="byoc_tls">加密专线接入</option>
                      <option value="platform_pool">平台共享号池</option>
                      <option value="reverse_reg">动态网关反向注册</option>
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">网关主机地址</FieldLabel>
                    <input
                      aria-label="网关主机地址"
                      value={trunkHost}
                      onChange={(e) => setTrunkHost(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">端口与传输协议</FieldLabel>
                    <div className="flex gap-2">
                      <input
                        aria-label="网关端口"
                        type="number"
                        value={trunkPort}
                        onChange={(e) => setTrunkPort(e.target.value)}
                        className="h-9 w-24 rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                      />
                      <select
                        aria-label="传输协议"
                        value={trunkTransport}
                        onChange={(e) => setTrunkTransport(e.target.value)}
                        className="h-9 flex-1 rounded-lg border border-white/[0.09] bg-[#171717] px-2 text-white outline-none"
                      >
                        <option value="udp">UDP</option>
                        <option value="tcp">TCP</option>
                        <option value="tls">TLS</option>
                      </select>
                    </div>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">鉴权账号（选填）</FieldLabel>
                    <input
                      aria-label="鉴权账号"
                      value={trunkAuthUser}
                      onChange={(e) => setTrunkAuthUser(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">鉴权密钥（只写不回显）</FieldLabel>
                    <input
                      aria-label="鉴权密钥"
                      type="password"
                      value={trunkSecret}
                      onChange={(e) => setTrunkSecret(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                </div>
                <div className="flex justify-end">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleCreateTrunk()}
                    className="rounded-lg bg-emerald-600 px-4 py-1.5 font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                  >
                    保存托管线路
                  </button>
                </div>
              </div>
            </div>
          )}

          {drawerTab === 'creds' && (
            <div className="space-y-4">
              <div className="space-y-2">
                {creds.length === 0 ? (
                  <div className="rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4 text-[#9b9b9b]">
                    该租户暂无平台托管模型凭据
                  </div>
                ) : (
                  creds.map((c) => (
                    <div
                      key={c.id}
                      className="flex items-center justify-between rounded-xl border border-white/[0.09] bg-white/[0.04] p-3"
                    >
                      <div className="space-y-1">
                        <div className="flex flex-wrap items-center gap-1.5 font-medium text-white">
                          <span>{c.name}</span>
                          <span className="rounded bg-white/10 px-1.5 py-0.5 text-[10px] text-[#c4c4c4]">
                            {CAT_LABEL[c.category] ?? '语音服务'}
                          </span>
                          <span className="rounded bg-white/[0.06] px-1.5 py-0.5 text-[10px] text-[#c4c4c4]">
                            {PROTOCOL_LABEL[c.protocol] ?? '语音服务'}
                          </span>
                          <span className={`rounded-full border px-2 py-0.5 text-[10px] ${probeHealthClass(c.probe_status)}`}>
                            {probeHealthText(c.probe_status, c.probe_rtt_ms)}
                          </span>
                        </div>
                        <div className="font-mono text-[11px] text-[#9b9b9b]">
                          {c.base_url} · {c.model_name || '默认模型'} · 密钥{' '}
                          {c.has_secret ? c.secret_hint || '已加密存储' : '免密内网'}
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={() => void handleDeleteCred(c.id)}
                        className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1 text-rose-200 hover:bg-rose-500/20"
                      >
                        移除
                      </button>
                    </div>
                  ))
                )}
              </div>

              <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-4">
                <div className="font-semibold text-white">新增平台托管模型凭据</div>
                <div className="grid grid-cols-2 gap-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">通道类型</FieldLabel>
                    <select
                      aria-label="托管通道类型"
                      value={credCategory}
                      onChange={(e) => setCredCategory(e.target.value as 'chat' | 'realtime' | 'asr' | 'tts')}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none"
                    >
                      <option value="chat">对话模型</option>
                      <option value="realtime">实时语音</option>
                      <option value="asr">语音识别</option>
                      <option value="tts">语音合成</option>
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">接口协议</FieldLabel>
                    <select
                      aria-label="托管接口协议"
                      value={credProtocol}
                      onChange={(e) => {
                        setCredProtocol(e.target.value)
                        setDraftProbe(null)
                      }}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none"
                    >
                      {Object.entries(PROTOCOL_LABEL).map(([val, label]) => (
                        <option key={val} value={val}>
                          {label}
                        </option>
                      ))}
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">通道名称</FieldLabel>
                    <input
                      aria-label="托管通道名称"
                      value={credName}
                      onChange={(e) => setCredName(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">模型名称</FieldLabel>
                    <input
                      aria-label="托管模型名称"
                      value={credModel}
                      onChange={(e) => setCredModel(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                </div>

                {credProtocol === 'openai_tts' && (
                  <div
                    role="note"
                    className="rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 text-[11px] leading-relaxed text-amber-100"
                  >
                    商用许可提示：标准兼容语音服务支持接入 IndexTTS-2.5、ZONOS3-Mini、voicebox 等节点。部署 IndexTTS-2.5 兼容节点前请确认商用营收阈值与授权合规。
                  </div>
                )}

                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">服务访问地址</FieldLabel>
                  <input
                    aria-label="托管服务访问地址"
                    value={credBaseUrl}
                    onChange={(e) => setCredBaseUrl(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                <div className="grid grid-cols-2 gap-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">鉴权方式</FieldLabel>
                    <select
                      aria-label="鉴权方式"
                      value={credScheme}
                      onChange={(e) => setCredScheme(e.target.value as 'bearer' | 'none' | 'header')}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none"
                    >
                      <option value="bearer">令牌鉴权</option>
                      <option value="header">自定义请求头</option>
                      <option value="none">内网免密</option>
                    </select>
                  </Field>
                  {credScheme !== 'none' && (
                    <Field className="flex flex-col gap-1">
                      <FieldLabel className="text-[#c4c4c4]">访问密钥（只写不回显）</FieldLabel>
                      <input
                        aria-label="托管访问密钥"
                        type="password"
                        value={credSecret}
                        onChange={(e) => setCredSecret(e.target.value)}
                        className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                      />
                    </Field>
                  )}
                </div>

                {draftProbe && (
                  <div
                    role="status"
                    className={`flex items-center justify-between rounded-lg border px-3 py-1.5 text-[11px] ${probeHealthClass(draftProbe.status)}`}
                  >
                    <span>{probeHealthText(draftProbe.status, draftProbe.ms)}</span>
                    <span className="truncate pl-2 opacity-90">{draftProbe.detail}</span>
                  </div>
                )}

                <div className="flex justify-end gap-2">
                  <button
                    type="button"
                    disabled={testingDraft || busy}
                    onClick={() => void handleTestDraftCred()}
                    className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-3 py-1.5 font-medium text-white/85 hover:bg-white/[0.12] disabled:opacity-50"
                  >
                    {testingDraft ? '测速中...' : '测试连通性'}
                  </button>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleCreateCred()}
                    className="rounded-lg bg-emerald-600 px-4 py-1.5 font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                  >
                    加密保存托管凭据
                  </button>
                </div>
              </div>
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
