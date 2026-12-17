import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useRef, useState } from 'react'
import { formatUserError } from '../err/biz-err'
import { apiFetch } from '../lib/bridge'
import { useAppStore } from '../lib/store'

export type VaultTab = 'creds' | 'trunks'
type CredCategory = 'chat' | 'realtime' | 'asr' | 'tts'
type CredProtocol =
  | 'openai_compat'
  | 'anthropic_compat'
  | 'strata_local'
  | 'doubao_rt'
  | 'bailian_rt'
  | 'moss_live'
  | 'minimax_tts'
  | 'local_asr'
  | 'local_tts'
  | 'local_qwen3'
  | 'local_moss'
  | 'local_ming'
  | 'local_voxcpm'
  | 'openai_tts'
type AuthScheme = 'none' | 'bearer' | 'header' | 'aksk_json'
type TrunkMode = 'static' | 'byoc_tls' | 'platform_pool' | 'reverse_reg'
type GovMode = 'ops_managed' | 'tenant_self'

interface ProviderCredRow {
  id: string
  category: CredCategory
  protocol: CredProtocol
  name: string
  base_url: string
  model_name: string
  auth_scheme: AuthScheme
  auth_header: string
  has_secret: boolean
  secret_hint: string
  managed_by: 'ops' | 'tenant'
  priority: number
  is_default: boolean
  enabled: boolean
  probe_status: string
  probe_rtt_ms?: number | null
  probe_detail?: string
}

interface TrunkVaultRow {
  id: string
  name: string
  mode: TrunkMode
  host: string
  port: number
  transport?: string
  auth_user?: string
  has_secret?: boolean
  secret_hint?: string
  managed_by?: 'ops' | 'tenant'
  cps_limit?: number
  enabled?: boolean
  probe_status?: string
  probe_rtt_ms?: number | null
  probe_detail?: string
  reg_source_addr?: string
  reg_user_agent?: string
  last_reg_at?: string
}

interface ScannedProvider {
  category: CredCategory
  protocol: CredProtocol
  name: string
  base_url: string
  models?: string[]
  rtt_ms?: number
}

interface ScannedTrunk {
  ip: string
  port: number
  transport?: string
  rtt_ms?: number
  user_agent?: string
  vendor_hint?: string
  vendor?: string
}

const CATEGORY_LABELS: Record<CredCategory, string> = {
  chat: '实时对话模型',
  realtime: '端到端语音模型',
  asr: '语音识别引擎',
  tts: '语音合成引擎',
}

const PROTOCOL_LABELS: Record<CredProtocol, string> = {
  openai_compat: 'OpenAI 兼容接口',
  anthropic_compat: 'Anthropic 兼容接口',
  strata_local: '内网 Strata 本地算力',
  doubao_rt: '豆包实时语音',
  bailian_rt: '百炼实时语音',
  moss_live: 'MOSS 实时语音',
  minimax_tts: 'MiniMax 云端语音',
  local_asr: '内网语音识别服务',
  local_tts: '内网语音合成服务',
  local_qwen3: '本地千问语音',
  local_moss: '本地开源语音',
  local_ming: '蚂蚁百灵本地轻量语音',
  local_voxcpm: 'VoxCPM2 本地高保真语音',
  openai_tts: '标准兼容语音服务',
}

function protocolLabel(proto?: string): string {
  if (!proto) return '语音服务'
  return PROTOCOL_LABELS[proto as CredProtocol] ?? '语音服务'
}

function latencyHealthLabel(status?: string, rttMs?: number | null): string {
  const base = probeStatusLabel(status)
  if (typeof rttMs !== 'number' || !Number.isFinite(rttMs) || rttMs <= 0) {
    return base
  }
  if (status === 'ok' || status === 'online') {
    const tier = rttMs <= 400 ? '响应流畅' : '延迟偏高'
    return `${base} · ${tier} · ${Math.round(rttMs)} 毫秒`
  }
  return `${base} · ${Math.round(rttMs)} 毫秒`
}

const AUTH_SCHEME_LABELS: Record<AuthScheme, string> = {
  none: '内网免密直连',
  bearer: 'Bearer 令牌鉴权',
  header: '自定义请求头鉴权',
  aksk_json: '双密钥结构鉴权',
}

const TRUNK_MODE_LABELS: Record<TrunkMode, string> = {
  static: '静态地址直连',
  byoc_tls: '自持加密专线',
  platform_pool: '平台号池托管',
  reverse_reg: '网关反向注册',
}

function probeBadgeClass(status?: string): string {
  if (status === 'ok' || status === 'online' || status === 'registered') {
    return 'border-emerald-400/40 bg-emerald-500/15 text-emerald-300'
  }
  if (status === 'warn' || status === 'auth_required' || status === 'degraded') {
    return 'border-amber-400/40 bg-amber-500/15 text-amber-300'
  }
  if (status === 'error' || status === 'failed' || status === 'offline') {
    return 'border-rose-400/40 bg-rose-500/15 text-rose-300'
  }
  return 'border-white/[0.16] bg-white/[0.06] text-[#c4c4c4]'
}

function probeStatusLabel(status?: string): string {
  switch (status) {
    case 'ok':
    case 'online':
      return '连通正常'
    case 'registered':
      return '已在线注册'
    case 'auth_required':
      return '信令可达待鉴权'
    case 'warn':
    case 'degraded':
      return '延迟偏高'
    case 'error':
    case 'failed':
    case 'offline':
      return '连接异常'
    default:
      return '未拨测'
  }
}

export function VaultPanel({
  initialTab = 'creds',
  onUpdated,
}: {
  initialTab?: VaultTab
  onUpdated?: () => void
}) {
  const { session, openModal, notify } = useAppStore()
  const [tab, setTab] = useState<VaultTab>(initialTab)
  const isOnprem = session?.edition === 'onprem'

  // Governance modes
  const [modelMode, setModelMode] = useState<GovMode>('tenant_self')
  const [sipMode, setSipMode] = useState<GovMode>('tenant_self')

  // Provider credentials state
  const [creds, setCreds] = useState<ProviderCredRow[]>([])
  const [catFilter, setCatFilter] = useState<'all' | CredCategory>('all')
  const [editingCredId, setEditingCredId] = useState('')
  const [credCategory, setCredCategory] = useState<CredCategory>('chat')
  const [credProtocol, setCredProtocol] = useState<CredProtocol>('openai_compat')
  const [credName, setCredName] = useState('')
  const [credBaseUrl, setCredBaseUrl] = useState('')
  const [credModel, setCredModel] = useState('')
  const [credAuthScheme, setCredAuthScheme] = useState<AuthScheme>('bearer')
  const [credAuthHeader, setCredAuthHeader] = useState('Authorization')
  const [credSecret, setCredSecret] = useState('')
  const [credPriority, setCredPriority] = useState(1)
  const [credDefault, setCredDefault] = useState(true)
  const [scannedProviders, setScannedProviders] = useState<ScannedProvider[]>([])
  const [scanningProviders, setScanningProviders] = useState(false)
  const [testingCredId, setTestingCredId] = useState('')
  const [draftProbe, setDraftProbe] = useState<{ ok: boolean; status: string; ms: number; detail: string } | null>(null)

  // SIP trunks state
  const [trunks, setTrunks] = useState<TrunkVaultRow[]>([])
  const [editingTrunkId, setEditingTrunkId] = useState('')
  const [trunkName, setTrunkName] = useState('')
  const [trunkMode, setTrunkMode] = useState<TrunkMode>('static')
  const [trunkHost, setTrunkHost] = useState('')
  const [trunkPort, setTrunkPort] = useState('5060')
  const [trunkTransport, setTrunkTransport] = useState<'udp' | 'tcp' | 'tls'>('udp')
  const [trunkAuthUser, setTrunkAuthUser] = useState('')
  const [trunkSecret, setTrunkSecret] = useState('')
  const [trunkCps, setTrunkCps] = useState('10')
  const [reverseReveal, setReverseReveal] = useState<{ authUser: string; authSecret: string; name: string } | null>(null)
  const [scanCidr, setScanCidr] = useState('')
  const [scannedTrunks, setScannedTrunks] = useState<ScannedTrunk[]>([])
  const [scanningTrunks, setScanningTrunks] = useState(false)
  const [testingTrunkId, setTestingTrunkId] = useState('')

  const [busySave, setBusySave] = useState(false)
  const [loadError, setLoadError] = useState('')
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
      const [cRes, tRes] = await Promise.allSettled([
        apiFetch<{
          items?: ProviderCredRow[]
          creds?: ProviderCredRow[]
          model_mode?: GovMode
        }>('GET', '/api/v1/creds', undefined, true),
        apiFetch<{
          items?: TrunkVaultRow[]
          trunks?: TrunkVaultRow[]
          sip_mode?: GovMode
        }>('GET', '/api/v1/trunks', undefined, true),
      ])
      if (!mountedRef.current) return
      if (cRes.status === 'fulfilled') {
        setCreds(cRes.value.items ?? cRes.value.creds ?? [])
        if (cRes.value.model_mode) setModelMode(cRes.value.model_mode)
      } else {
        setLoadError(formatUserError(cRes.reason, '模型凭据列表加载失败，请稍后重试'))
      }
      if (tRes.status === 'fulfilled') {
        setTrunks(tRes.value.items ?? tRes.value.trunks ?? [])
        if (tRes.value.sip_mode) setSipMode(tRes.value.sip_mode)
      }
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '凭据金库数据加载失败，请稍后重试'))
      }
    }
  }, [])

  useEffect(() => {
    void loadAll()
  }, [loadAll])

  const resetCredForm = () => {
    setEditingCredId('')
    setCredCategory('chat')
    setCredProtocol('openai_compat')
    setCredName('')
    setCredBaseUrl('')
    setCredModel('')
    setCredAuthScheme('bearer')
    setCredAuthHeader('Authorization')
    setCredSecret('')
    setCredPriority(1)
    setCredDefault(true)
    setDraftProbe(null)
  }

  const startEditCred = (row: ProviderCredRow) => {
    setEditingCredId(row.id)
    setCredCategory(row.category)
    setCredProtocol(row.protocol)
    setCredName(row.name)
    setCredBaseUrl(row.base_url)
    setCredModel(row.model_name)
    setCredAuthScheme(row.auth_scheme)
    setCredAuthHeader(row.auth_header || 'Authorization')
    setCredSecret('')
    setCredPriority(row.priority || 1)
    setCredDefault(Boolean(row.is_default))
  }

  const saveCred = async () => {
    if (modelMode === 'ops_managed') {
      notify('当前域已锁定托管', '模型与语音通道由平台总后台托管，当前为只读状态', 'error')
      return
    }
    if (!credName.trim() || !credBaseUrl.trim()) {
      notify('请补全必填信息', '通道名称与服务地址不能为空', 'error')
      return
    }
    if (!editingCredId && credAuthScheme !== 'none' && !credSecret.trim()) {
      notify('缺少访问密钥', '非免密通道新建时须填写访问密钥，保存后将加密存储且不可回显', 'error')
      return
    }
    setBusySave(true)
    try {
      const body: Record<string, unknown> = {
        category: credCategory,
        protocol: credProtocol,
        name: credName.trim(),
        base_url: credBaseUrl.trim(),
        model_name: credModel.trim(),
        auth_scheme: credAuthScheme,
        auth_header: credAuthHeader.trim() || 'Authorization',
        priority: credPriority,
        is_default: credDefault,
        enabled: true,
      }
      if (credSecret.trim()) {
        body.secret = credSecret.trim()
      }
      if (editingCredId) {
        await apiFetch('PATCH', `/api/v1/creds/${encodeURIComponent(editingCredId)}`, body, true)
        notify('凭据已更新', '已加密写入租户金库并触发节点热刷新', 'success')
      } else {
        await apiFetch('POST', '/api/v1/creds', body, true)
        notify('凭据已加密入库', '密钥已完成信封加密，后续仅展示脱敏尾号', 'success')
      }
      resetCredForm()
      await loadAll()
      onUpdated?.()
    } catch (err) {
      notify('保存模型凭据失败', formatUserError(err, '请检查服务地址、鉴权方式与密钥是否完整'), 'error')
    } finally {
      setBusySave(false)
    }
  }

  const testCred = async (credId?: string) => {
    const key = credId || 'draft'
    setTestingCredId(key)
    try {
      const payload = credId
        ? { cred_id: credId }
        : {
            category: credCategory,
            protocol: credProtocol,
            base_url: credBaseUrl.trim(),
            model_name: credModel.trim(),
            auth_scheme: credAuthScheme,
            auth_header: credAuthHeader.trim() || 'Authorization',
            secret: credSecret.trim(),
          }
      const res = await apiFetch<{
        ok?: boolean
        status?: string
        rtt_ms?: number
        first_token_ms?: number
        detail?: string
      }>('POST', '/api/v1/providers/test', payload, true)
      const ms = res.first_token_ms ?? res.rtt_ms ?? 0
      const ok = res.ok !== false
      const status = res.status || (ok ? (ms > 400 ? 'degraded' : 'ok') : 'failed')
      if (!credId) {
        setDraftProbe({
          ok,
          status,
          ms,
          detail: res.detail || (ok ? `首包响应 ${ms} 毫秒` : '通道拨测未通过'),
        })
      }
      notify(
        ok ? '通道拨测通过' : '通道拨测异常',
        res.detail || `首包耗时 ${ms} 毫秒`,
        ok ? 'success' : 'error',
      )
      if (credId) await loadAll()
    } catch (err) {
      notify('通道测速失败', formatUserError(err, '无法连通目标模型服务，请核对地址与密钥'), 'error')
    } finally {
      setTestingCredId('')
    }
  }

  const scanLocalProviders = async () => {
    setScanningProviders(true)
    try {
      const res = await apiFetch<{
        endpoints?: ScannedProvider[]
        items?: ScannedProvider[]
        providers?: ScannedProvider[]
      }>(
        'POST',
        '/api/v1/providers/scan',
        {},
        true,
      )
      const list = res.endpoints ?? res.items ?? res.providers ?? []
      setScannedProviders(list)
      notify(
        list.length > 0 ? '内网算力嗅探完成' : '未发现可用本地算力',
        list.length > 0 ? `检测到 ${list.length} 个内网推理与语音服务` : '请确认本地算力节点已启动并开放内网端口',
        list.length > 0 ? 'success' : 'info',
      )
    } catch (err) {
      notify('算力端口嗅探失败', formatUserError(err, '内网算力探测未完成，请稍后重试'), 'error')
    } finally {
      setScanningProviders(false)
    }
  }

  const resetTrunkForm = () => {
    setEditingTrunkId('')
    setTrunkName('')
    setTrunkMode('static')
    setTrunkHost('')
    setTrunkPort('5060')
    setTrunkTransport('udp')
    setTrunkAuthUser('')
    setTrunkSecret('')
    setTrunkCps('10')
  }

  const startEditTrunk = (row: TrunkVaultRow) => {
    setEditingTrunkId(row.id)
    setTrunkName(row.name)
    setTrunkMode(row.mode || 'static')
    setTrunkHost(row.host || '')
    setTrunkPort(String(row.port || 5060))
    setTrunkTransport((row.transport as 'udp' | 'tcp' | 'tls') || 'udp')
    setTrunkAuthUser(row.auth_user || '')
    setTrunkSecret('')
    setTrunkCps(String(row.cps_limit || 10))
  }

  const saveTrunk = async () => {
    if (sipMode === 'ops_managed') {
      notify('当前域已锁定托管', '语音线路当前由平台总后台托管，暂不可自行修改', 'error')
      return
    }
    if (!trunkName.trim()) {
      notify('请填写线路名称', '便于路由编排时识别该中继网关', 'error')
      return
    }
    if (trunkMode !== 'reverse_reg' && !trunkHost.trim()) {
      notify('请填写网关地址', '静态直连与自持专线须填写语音网关主机地址', 'error')
      return
    }
    setBusySave(true)
    try {
      const body: Record<string, unknown> = {
        name: trunkName.trim(),
        mode: trunkMode,
        host: trunkMode === 'reverse_reg' ? '' : trunkHost.trim(),
        port: Number(trunkPort) || (trunkTransport === 'tls' ? 5061 : 5060),
        transport: trunkTransport,
        auth_user: trunkAuthUser.trim(),
        cps_limit: Math.max(1, Number(trunkCps) || 10),
        enabled: true,
      }
      if (trunkSecret.trim()) {
        body.secret = trunkSecret.trim()
      }
      if (editingTrunkId) {
        await apiFetch('PATCH', `/api/v1/trunks/${encodeURIComponent(editingTrunkId)}`, body, true)
        notify('语音线路已更新', '信令路由快照已实时刷新', 'success')
      } else {
        const res = await apiFetch<{
          auth_user?: string
          auth_secret?: string
          trunk?: { auth_user?: string }
        }>('POST', '/api/v1/trunks', body, true)
        if (trunkMode === 'reverse_reg' && res.auth_secret) {
          setReverseReveal({
            name: trunkName.trim(),
            authUser: res.auth_user || res.trunk?.auth_user || trunkAuthUser.trim(),
            authSecret: res.auth_secret,
          })
        }
        notify('语音线路已创建', '凭据已加密入库并即时生效', 'success')
      }
      resetTrunkForm()
      await loadAll()
      onUpdated?.()
    } catch (err) {
      notify('保存语音线路失败', formatUserError(err, '请核对网关地址、端口与鉴权密钥'), 'error')
    } finally {
      setBusySave(false)
    }
  }

  const probeTrunk = async (id: string) => {
    setTestingTrunkId(id)
    try {
      const res = await apiFetch<{
        ok?: boolean
        status?: string
        probe_status?: string
        rtt_ms?: number
        probe_rtt_ms?: number
        detail?: string
        probe_detail?: string
      }>('POST', `/api/v1/trunks/${encodeURIComponent(id)}/test`, {}, true)
      const rtt = res.probe_rtt_ms ?? res.rtt_ms
      const detail = res.probe_detail || res.detail || (rtt !== undefined ? `往返耗时 ${rtt} 毫秒` : '信令探测完成')
      notify(res.ok === false ? '线路拨测异常' : '线路拨测完成', detail, res.ok === false ? 'error' : 'success')
      await loadAll()
      onUpdated?.()
    } catch (err) {
      notify('线路拨测失败', formatUserError(err, '语音网关信令探测超时或被拒绝'), 'error')
    } finally {
      setTestingTrunkId('')
    }
  }

  const scanLanTrunks = async () => {
    setScanningTrunks(true)
    try {
      const res = await apiFetch<{
        gateways?: ScannedTrunk[]
        hits?: ScannedTrunk[]
        items?: ScannedTrunk[]
      }>(
        'POST',
        '/api/v1/trunks/scan',
        scanCidr.trim() ? { cidr: scanCidr.trim() } : {},
        true,
      )
      const list = res.gateways ?? res.hits ?? res.items ?? []
      setScannedTrunks(list)
      notify(
        list.length > 0 ? '内网语音网关扫描完成' : '未发现内网语音网关',
        list.length > 0 ? `发现 ${list.length} 台响应信令探针的设备` : '可尝试手动输入所在私网网段或改用反向注册模式',
        list.length > 0 ? 'success' : 'info',
      )
    } catch (err) {
      notify('内网扫描失败', formatUserError(err, '网关扫描未完成，请核对网段格式'), 'error')
    } finally {
      setScanningTrunks(false)
    }
  }

  const visibleCreds = creds.filter((c) => catFilter === 'all' || c.category === catFilter)

  return (
    <section
      data-testid="tenant-vault-panel"
      className="space-y-4 rounded-2xl border border-white/[0.09] bg-[#171717]/90 p-4 text-xs backdrop-blur-md"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <h2 className="text-sm font-semibold text-white">机构加密凭据金库</h2>
          <span className="rounded-full border border-white/[0.09] bg-white/[0.04] px-2.5 py-0.5 text-[11px] text-[#c4c4c4]">
            只写不读 · 零明文回显
          </span>
        </div>
        <div className="flex gap-1.5">
          <button
            type="button"
            onClick={() => setTab('creds')}
            className={`rounded-full px-3 py-1 transition-colors ${
              tab === 'creds' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.05] text-[#c4c4c4] hover:bg-white/[0.1]'
            }`}
          >
            模型与语音通道（{creds.length}）
          </button>
          <button
            type="button"
            onClick={() => setTab('trunks')}
            className={`rounded-full px-3 py-1 transition-colors ${
              tab === 'trunks' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.05] text-[#c4c4c4] hover:bg-white/[0.1]'
            }`}
          >
            语音中继线路（{trunks.length}）
          </button>
        </div>
      </div>

      {loadError && (
        <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-rose-200">{loadError}</div>
      )}

      {tab === 'creds' && (
        <div className="space-y-4">
          {modelMode === 'ops_managed' && (
            <div
              data-testid="model-ops-locked-banner"
              role="status"
              className="rounded-xl border border-amber-400/40 bg-amber-500/15 px-3.5 py-2.5 text-amber-100"
            >
              当前机构的模型与语音通道处于「平台统一托管」模式，仅可查看连通健康态，暂不可新增或修改自配密钥。如需自主配置请联系平台总管切换治理策略。
            </div>
          )}

          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap gap-1.5">
              {(['all', 'chat', 'realtime', 'asr', 'tts'] as const).map((cat) => (
                <button
                  key={cat}
                  type="button"
                  onClick={() => setCatFilter(cat)}
                  className={`rounded-full px-2.5 py-1 text-[11px] ${
                    catFilter === cat ? 'bg-sky-500/25 text-[#c4c4c4]' : 'bg-white/[0.04] text-[#9b9b9b]'
                  }`}
                >
                  {cat === 'all' ? '全部通道' : CATEGORY_LABELS[cat]}
                </button>
              ))}
            </div>
            {isOnprem && modelMode !== 'ops_managed' && (
              <button
                type="button"
                disabled={scanningProviders}
                onClick={() => void scanLocalProviders()}
                className="rounded-full border border-emerald-400/40 bg-emerald-500/15 px-3 py-1 text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-50"
              >
                {scanningProviders ? '嗅探内网算力中' : '嗅探本机与内网算力'}
              </button>
            )}
          </div>

          {scannedProviders.length > 0 && (
            <div className="space-y-2 rounded-xl border border-emerald-400/30 bg-emerald-500/10 p-3">
              <div className="font-medium text-emerald-200">发现可用内网算力服务（点击填充表单）</div>
              <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
                {scannedProviders.map((sp, idx) => (
                  <div
                    key={`${sp.base_url}-${idx}`}
                    className="flex items-center justify-between rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 py-2"
                  >
                    <div>
                      <div className="font-medium text-white">
                        {sp.name} · {CATEGORY_LABELS[sp.category] ?? '语音服务'}
                      </div>
                      <div className="font-mono text-[11px] text-[#c4c4c4]">
                        {sp.base_url}
                        {sp.models && sp.models.length > 0 ? ` · ${sp.models[0]}` : ''}
                      </div>
                    </div>
                    <button
                      type="button"
                      onClick={() => {
                        setEditingCredId('')
                        setCredCategory(sp.category)
                        setCredProtocol(sp.protocol)
                        setCredName(sp.name)
                        setCredBaseUrl(sp.base_url)
                        setCredModel(sp.models?.[0] || '')
                        setCredAuthScheme('none')
                        setCredSecret('')
                        notify('已填充算力参数', '确认后点击下方「加密保存」即可生效', 'info')
                      }}
                      className="rounded-lg bg-emerald-600 px-2.5 py-1 text-[11px] text-white hover:bg-emerald-500"
                    >
                      一键绑定
                    </button>
                  </div>
                ))}
              </div>
            </div>
          )}

          <div className="grid grid-cols-12 gap-4">
            <div className="col-span-12 space-y-2 lg:col-span-7">
              {visibleCreds.length === 0 ? (
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-center text-[#9b9b9b]">
                  暂无已配置的模型或语音凭据，当前自动沿用平台默认池
                </div>
              ) : (
                visibleCreds.map((c) => {
                  const isOps = c.managed_by === 'ops'
                  return (
                    <div
                      key={c.id}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3"
                    >
                      <div className="space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-semibold text-white">{c.name}</span>
                          <span className="rounded bg-white/10 px-2 py-0.5 text-[11px] text-[#c4c4c4]">
                            {CATEGORY_LABELS[c.category] ?? '语音服务'}
                          </span>
                          <span className="rounded bg-white/[0.06] px-2 py-0.5 text-[11px] text-[#c4c4c4]">
                            {protocolLabel(c.protocol)}
                          </span>
                          {c.is_default && (
                            <span className="rounded bg-emerald-500/20 px-2 py-0.5 text-[11px] text-emerald-300">
                              默认主用
                            </span>
                          )}
                          <span className={`rounded-full border px-2 py-0.5 text-[11px] ${probeBadgeClass(c.probe_status)}`}>
                            {latencyHealthLabel(c.probe_status, c.probe_rtt_ms)}
                          </span>
                        </div>
                        {isOps ? (
                          <div className="text-[11px] text-[#9b9b9b]">由平台总后台统一托管 · 连接地址与凭据已隐藏</div>
                        ) : (
                          <div className="font-mono text-[11px] text-[#9b9b9b]">
                            {c.base_url} {c.model_name ? `· ${c.model_name}` : ''} ·{' '}
                            {c.auth_scheme === 'none'
                              ? '内网免密'
                              : c.has_secret
                                ? `密钥 ${c.secret_hint || '已加密'}`
                                : '未配置密钥'}
                          </div>
                        )}
                      </div>

                      {!isOps && modelMode !== 'ops_managed' && (
                        <div className="flex items-center gap-1.5">
                          <button
                            type="button"
                            disabled={testingCredId === c.id}
                            onClick={() => void testCred(c.id)}
                            className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-2.5 py-1 text-[11px] text-[#c4c4c4] hover:brightness-105/25 disabled:opacity-50"
                          >
                            {testingCredId === c.id ? '测速中' : '测速'}
                          </button>
                          <button
                            type="button"
                            onClick={() => startEditCred(c)}
                            className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.12]"
                          >
                            编辑
                          </button>
                          <button
                            type="button"
                            onClick={() =>
                              openModal({
                                kind: 'confirm_slide',
                                title: `删除通道凭据 ${c.name}`,
                                description: '删除后该通道将从本机构路由中移除，且密文无法恢复。',
                                confirmLabel: '向右滑动确认删除',
                                danger: true,
                                onConfirm: async () => {
                                  try {
                                    await apiFetch('DELETE', `/api/v1/creds/${encodeURIComponent(c.id)}`, undefined, true)
                                    await loadAll()
                                    onUpdated?.()
                                    notify('通道凭据已删除', c.name, 'success')
                                  } catch (err) {
                                    notify('删除凭据失败', formatUserError(err, '无法删除该凭据'), 'error')
                                    throw err
                                  }
                                },
                              })
                            }
                            className="rounded-lg border border-rose-500/30 px-2.5 py-1 text-[11px] text-rose-300 hover:bg-rose-500/15"
                          >
                            删除
                          </button>
                        </div>
                      )}
                    </div>
                  )
                })
              )}
            </div>

            <div className="col-span-12 space-y-2.5 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3.5 lg:col-span-5">
              <div className="flex items-center justify-between">
                <span className="font-semibold text-white">
                  {editingCredId ? '编辑模型与语音凭据' : '新增模型与语音凭据'}
                </span>
                {editingCredId && (
                  <button type="button" onClick={resetCredForm} className="text-[11px] text-[#81ff07] hover:underline">
                    取消编辑
                  </button>
                )}
              </div>

              <div className="grid grid-cols-2 gap-2.5">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">通道类型</FieldLabel>
                  <select
                    aria-label="通道类型"
                    disabled={modelMode === 'ops_managed'}
                    value={credCategory}
                    onChange={(e) => setCredCategory(e.target.value as CredCategory)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white disabled:opacity-50"
                  >
                    {(Object.keys(CATEGORY_LABELS) as CredCategory[]).map((k) => (
                      <option key={k} value={k}>
                        {CATEGORY_LABELS[k]}
                      </option>
                    ))}
                  </select>
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">协议适配</FieldLabel>
                  <select
                    aria-label="协议适配"
                    disabled={modelMode === 'ops_managed'}
                    value={credProtocol}
                    onChange={(e) => {
                      setCredProtocol(e.target.value as CredProtocol)
                      setDraftProbe(null)
                    }}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white disabled:opacity-50"
                  >
                    {(Object.keys(PROTOCOL_LABELS) as CredProtocol[]).map((k) => (
                      <option key={k} value={k}>
                        {PROTOCOL_LABELS[k]}
                      </option>
                    ))}
                  </select>
                </Field>
              </div>

              {credProtocol === 'openai_tts' && (
                <div
                  role="note"
                  className="rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 text-[11px] leading-relaxed text-amber-100"
                >
                  商用许可提示：标准兼容语音服务可对接 IndexTTS-2.5、ZONOS3-Mini、voicebox 等兼容节点。若选用 IndexTTS-2.5 节点，请提前核验机构年营收与商用授权阈值，并确保仅接入合规商用模型权重。
                </div>
              )}

              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">通道名称</FieldLabel>
                <input
                  aria-label="通道名称"
                  disabled={modelMode === 'ops_managed'}
                  value={credName}
                  onChange={(e) => setCredName(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                />
              </Field>

              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">服务端点地址</FieldLabel>
                <input
                  aria-label="服务端点地址"
                  disabled={modelMode === 'ops_managed'}
                  value={credBaseUrl}
                  onChange={(e) => setCredBaseUrl(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                />
                <span className="text-[11px] text-[#9b9b9b]">
                  {isOnprem ? '支持内网算力地址与 HTTPS 云端接口' : '云端模式仅允许标准 HTTPS 或 WSS 安全地址'}
                </span>
              </Field>

              <div className="grid grid-cols-2 gap-2.5">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">模型或音色标识</FieldLabel>
                  <input
                    aria-label="模型或音色标识"
                    disabled={modelMode === 'ops_managed'}
                    value={credModel}
                    onChange={(e) => setCredModel(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                  />
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">鉴权方式</FieldLabel>
                  <select
                    aria-label="鉴权方式"
                    disabled={modelMode === 'ops_managed'}
                    value={credAuthScheme}
                    onChange={(e) => setCredAuthScheme(e.target.value as AuthScheme)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white disabled:opacity-50"
                  >
                    {(Object.keys(AUTH_SCHEME_LABELS) as AuthScheme[]).map((k) => (
                      <option key={k} value={k}>
                        {AUTH_SCHEME_LABELS[k]}
                      </option>
                    ))}
                  </select>
                </Field>
              </div>

              {credAuthScheme === 'header' && (
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">自定义鉴权请求头</FieldLabel>
                  <input
                    aria-label="自定义鉴权请求头"
                    disabled={modelMode === 'ops_managed'}
                    value={credAuthHeader}
                    onChange={(e) => setCredAuthHeader(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                  />
                </Field>
              )}

              {credAuthScheme !== 'none' && (
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">访问密钥（加密存储不回显）</FieldLabel>
                  <input
                    aria-label="访问密钥"
                    type="password"
                    autoComplete="new-password"
                    disabled={modelMode === 'ops_managed'}
                    value={credSecret}
                    onChange={(e) => setCredSecret(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                  />
                  <span className="text-[11px] text-[#9b9b9b]">
                    {editingCredId
                      ? '留空将沿用原密文；若修改了服务地址或鉴权头则必须重新输入完整密钥'
                      : '仅写入加密金库，保存后任何界面均不再展示明文'}
                  </span>
                </Field>
              )}

              {draftProbe && (
                <div
                  role="status"
                  className={`flex items-center justify-between rounded-lg border px-3 py-1.5 text-[11px] ${probeBadgeClass(draftProbe.status)}`}
                >
                  <span>{latencyHealthLabel(draftProbe.status, draftProbe.ms)}</span>
                  <span className="truncate pl-2 opacity-90">{draftProbe.detail}</span>
                </div>
              )}

              <div className="flex items-center justify-between pt-1">
                <label className="inline-flex items-center gap-2 text-[#c4c4c4]">
                  <input
                    type="checkbox"
                    disabled={modelMode === 'ops_managed'}
                    checked={credDefault}
                    onChange={(e) => setCredDefault(e.target.checked)}
                    className="size-4 accent-sky-500"
                  />
                  <span>设为该类别默认主用</span>
                </label>
                <div className="flex items-center gap-2">
                  <button
                    type="button"
                    disabled={modelMode === 'ops_managed' || testingCredId === 'draft'}
                    onClick={() => void testCred()}
                    className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-3 py-1.5 text-white/85 hover:bg-white/[0.12] disabled:opacity-40"
                  >
                    {testingCredId === 'draft' ? '测速中' : '先测速'}
                  </button>
                  <button
                    type="button"
                    disabled={modelMode === 'ops_managed' || busySave}
                    onClick={() => void saveCred()}
                    className="rounded-lg bg-[#81ff07] px-3.5 py-1.5 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-40"
                  >
                    {busySave ? '保存中' : '加密保存'}
                  </button>
                </div>
              </div>
            </div>
          </div>
        </div>
      )}

      {tab === 'trunks' && (
        <div className="space-y-4">
          {sipMode === 'ops_managed' && (
            <div
              data-testid="sip-ops-locked-banner"
              role="status"
              className="rounded-xl border border-amber-400/40 bg-amber-500/15 px-3.5 py-2.5 text-amber-100"
            >
              当前机构的语音线路处于「平台统一托管」模式，仅可查看线路连通状态，暂不可增删改自配网关。如需自主接入专线请联系平台总管切换托管模式。
            </div>
          )}

          {reverseReveal && (
            <div
              data-testid="reverse-reg-reveal"
              className="space-y-2 rounded-xl border border-emerald-400/40 bg-emerald-500/15 p-3.5 text-emerald-100"
            >
              <div className="flex items-center justify-between font-semibold">
                <span>反向注册凭据已生成（{reverseReveal.name} · 仅本次展示）</span>
                <button
                  type="button"
                  onClick={() => setReverseReveal(null)}
                  className="text-[11px] text-emerald-200 hover:underline"
                >
                  已抄录并关闭
                </button>
              </div>
              <div className="grid grid-cols-1 gap-2 font-mono text-[11px] sm:grid-cols-2">
                <div className="rounded-lg bg-black/30 px-2.5 py-1.5">鉴权账号：{reverseReveal.authUser}</div>
                <div className="rounded-lg bg-black/30 px-2.5 py-1.5">注册密钥：{reverseReveal.authSecret}</div>
              </div>
              <button
                type="button"
                onClick={() => {
                  const text = `账号: ${reverseReveal.authUser}\n密钥: ${reverseReveal.authSecret}`
                  void navigator.clipboard?.writeText(text)
                  notify('已复制反向注册凭据', '请粘贴至内网语音网关的 SIP 注册配置中', 'success')
                }}
                className="rounded-lg bg-emerald-600 px-3 py-1 text-[11px] font-medium text-white hover:bg-emerald-500"
              >
                复制账号与密钥
              </button>
            </div>
          )}

          {isOnprem && sipMode !== 'ops_managed' && (
            <div className="flex flex-wrap items-end justify-between gap-2 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
              <Field className="flex min-w-52 flex-1 flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">按需扫描内网语音网关（选填私网网段）</FieldLabel>
                <input
                  aria-label="内网扫描网段"
                  value={scanCidr}
                  onChange={(e) => setScanCidr(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
                <span className="text-[11px] text-[#9b9b9b]">留空则自动探测本机所在内网网段 5060 与 5061 端口</span>
              </Field>
              <button
                type="button"
                disabled={scanningTrunks}
                onClick={() => void scanLanTrunks()}
                className="h-9 rounded-lg border border-emerald-400/40 bg-emerald-500/15 px-3.5 text-emerald-200 hover:bg-emerald-500/25 disabled:opacity-50"
              >
                {scanningTrunks ? '扫描网关中' : '扫描内网语音网关'}
              </button>
            </div>
          )}

          {scannedTrunks.length > 0 && (
            <div className="space-y-2 rounded-xl border border-emerald-400/30 bg-emerald-500/10 p-3">
              <div className="font-medium text-emerald-200">发现内网语音网关（点击一键填入）</div>
              <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
                {scannedTrunks.map((st, idx) => (
                  <div
                    key={`${st.ip}:${st.port}-${idx}`}
                    className="flex items-center justify-between rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 py-2"
                  >
                    <div>
                      <div className="font-mono text-white">
                        {st.ip}:{st.port}
                      </div>
                      <div className="text-[11px] text-[#c4c4c4]">
                        {st.vendor_hint || st.vendor || st.user_agent || '标准语音网关'}
                        {typeof st.rtt_ms === 'number' ? ` · ${st.rtt_ms}ms` : ''}
                      </div>
                    </div>
                    <button
                      type="button"
                      onClick={() => {
                        setEditingTrunkId('')
                        setTrunkName(st.vendor_hint || st.vendor || `内网网关 ${st.ip}`)
                        setTrunkMode('static')
                        setTrunkHost(st.ip)
                        setTrunkPort(String(st.port))
                        setTrunkTransport((st.transport as 'udp' | 'tcp' | 'tls') || (st.port === 5061 ? 'tls' : 'udp'))
                        notify('已填充网关参数', '确认鉴权信息后点击保存即可纳管', 'info')
                      }}
                      className="rounded-lg bg-emerald-600 px-2.5 py-1 text-[11px] text-white hover:bg-emerald-500"
                    >
                      一键纳管
                    </button>
                  </div>
                ))}
              </div>
            </div>
          )}

          <div className="grid grid-cols-12 gap-4">
            <div className="col-span-12 space-y-2 lg:col-span-7">
              {trunks.length === 0 ? (
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-center text-[#9b9b9b]">
                  暂无已纳管语音线路
                </div>
              ) : (
                trunks.map((t) => {
                  const isOps = t.managed_by === 'ops'
                  return (
                    <div
                      key={t.id}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3"
                    >
                      <div className="space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-semibold text-white">{t.name}</span>
                          <span className="rounded bg-white/10 px-2 py-0.5 text-[11px] text-[#c4c4c4]">
                            {TRUNK_MODE_LABELS[t.mode] ?? '标准接入'}
                          </span>
                          <span className={`rounded-full border px-2 py-0.5 text-[11px] ${probeBadgeClass(t.probe_status)}`}>
                            {probeStatusLabel(t.probe_status)}
                            {typeof t.probe_rtt_ms === 'number' ? ` · ${t.probe_rtt_ms}ms` : ''}
                          </span>
                        </div>
                        {isOps ? (
                          <div className="text-[11px] text-[#9b9b9b]">由平台总后台托管 · 网关地址与凭据已隐藏</div>
                        ) : (
                          <div className="font-mono text-[11px] text-[#9b9b9b]">
                            {t.mode === 'reverse_reg'
                              ? t.reg_source_addr
                                ? `源地址 ${t.reg_source_addr} · ${t.reg_user_agent || '已注册'}`
                                : '等待语音网关发起反向注册'
                              : `${t.host || '未配置'}:${t.port || 5060}`}
                            {t.has_secret ? ` · 密钥 ${t.secret_hint || '已加密'}` : ''}
                          </div>
                        )}
                      </div>

                      {!isOps && sipMode !== 'ops_managed' && (
                        <div className="flex items-center gap-1.5">
                          <button
                            type="button"
                            disabled={testingTrunkId === t.id}
                            onClick={() => void probeTrunk(t.id)}
                            className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-2.5 py-1 text-[11px] text-[#c4c4c4] hover:brightness-105/25 disabled:opacity-50"
                          >
                            {testingTrunkId === t.id ? '拨测中' : '信令拨测'}
                          </button>
                          <button
                            type="button"
                            onClick={() => startEditTrunk(t)}
                            className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.12]"
                          >
                            编辑
                          </button>
                          <button
                            type="button"
                            onClick={() =>
                              openModal({
                                kind: 'confirm_slide',
                                title: `删除语音线路 ${t.name}`,
                                description: '删除后该线路关联的路由将无法继续呼出或接听。',
                                confirmLabel: '向右滑动确认删除',
                                danger: true,
                                onConfirm: async () => {
                                  try {
                                    await apiFetch('DELETE', `/api/v1/trunks/${encodeURIComponent(t.id)}`, undefined, true)
                                    await loadAll()
                                    onUpdated?.()
                                    notify('语音线路已删除', t.name, 'success')
                                  } catch (err) {
                                    notify('删除线路失败', formatUserError(err, '无法删除该语音线路'), 'error')
                                    throw err
                                  }
                                },
                              })
                            }
                            className="rounded-lg border border-rose-500/30 px-2.5 py-1 text-[11px] text-rose-300 hover:bg-rose-500/15"
                          >
                            删除
                          </button>
                        </div>
                      )}
                    </div>
                  )
                })
              )}
            </div>

            <div className="col-span-12 space-y-2.5 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3.5 lg:col-span-5">
              <div className="flex items-center justify-between">
                <span className="font-semibold text-white">
                  {editingTrunkId ? '编辑语音中继线路' : '新增语音中继线路'}
                </span>
                {editingTrunkId && (
                  <button type="button" onClick={resetTrunkForm} className="text-[11px] text-[#81ff07] hover:underline">
                    取消编辑
                  </button>
                )}
              </div>

              <div className="grid grid-cols-2 gap-2.5">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">线路名称</FieldLabel>
                  <input
                    aria-label="线路名称"
                    disabled={sipMode === 'ops_managed'}
                    value={trunkName}
                    onChange={(e) => setTrunkName(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                  />
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">接入方式</FieldLabel>
                  <select
                    aria-label="接入方式"
                    disabled={sipMode === 'ops_managed'}
                    value={trunkMode}
                    onChange={(e) => setTrunkMode(e.target.value as TrunkMode)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white disabled:opacity-50"
                  >
                    <option value="static">静态地址直连</option>
                    <option value="byoc_tls">自持加密专线</option>
                    <option value="reverse_reg">网关反向注册</option>
                  </select>
                </Field>
              </div>

              {trunkMode !== 'reverse_reg' && (
                <div className="grid grid-cols-3 gap-2">
                  <Field className="col-span-2 flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">网关主机地址</FieldLabel>
                    <input
                      aria-label="网关主机地址"
                      disabled={sipMode === 'ops_managed'}
                      value={trunkHost}
                      onChange={(e) => setTrunkHost(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">端口</FieldLabel>
                    <input
                      aria-label="端口"
                      disabled={sipMode === 'ops_managed'}
                      value={trunkPort}
                      onChange={(e) => setTrunkPort(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                    />
                  </Field>
                </div>
              )}

              <div className="grid grid-cols-2 gap-2.5">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">传输协议</FieldLabel>
                  <select
                    aria-label="传输协议"
                    disabled={sipMode === 'ops_managed'}
                    value={trunkTransport}
                    onChange={(e) => setTrunkTransport(e.target.value as 'udp' | 'tcp' | 'tls')}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white disabled:opacity-50"
                  >
                    <option value="udp">UDP 标准信令</option>
                    <option value="tcp">TCP 可靠信令</option>
                    <option value="tls">TLS 加密信令</option>
                  </select>
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">每秒并发上限</FieldLabel>
                  <input
                    aria-label="每秒并发上限"
                    type="number"
                    min={1}
                    max={200}
                    disabled={sipMode === 'ops_managed'}
                    value={trunkCps}
                    onChange={(e) => setTrunkCps(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                  />
                </Field>
              </div>

              {trunkMode !== 'reverse_reg' ? (
                <div className="grid grid-cols-2 gap-2.5">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">SIP 鉴权账号（选填）</FieldLabel>
                    <input
                      aria-label="SIP 鉴权账号"
                      disabled={sipMode === 'ops_managed'}
                      value={trunkAuthUser}
                      onChange={(e) => setTrunkAuthUser(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">SIP 注册密钥（选填）</FieldLabel>
                    <input
                      aria-label="SIP 注册密钥"
                      type="password"
                      autoComplete="new-password"
                      disabled={sipMode === 'ops_managed'}
                      value={trunkSecret}
                      onChange={(e) => setTrunkSecret(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)] disabled:opacity-50"
                    />
                  </Field>
                </div>
              ) : (
                <div className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 p-2.5 text-[11px] text-[#c4c4c4]">
                  保存后系统将自动生成全局唯一的反向注册账号与高熵密钥，供弱电井动态地址语音网关主动注册接入。
                </div>
              )}

              <div className="flex justify-end pt-1">
                <button
                  type="button"
                  disabled={sipMode === 'ops_managed' || busySave}
                  onClick={() => void saveTrunk()}
                  className="rounded-lg bg-[#81ff07] px-3.5 py-1.5 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-40"
                >
                  {busySave ? '保存中' : trunkMode === 'reverse_reg' && !editingTrunkId ? '生成反向注册凭据' : '加密保存线路'}
                </button>
              </div>
            </div>
          </div>
        </div>
      )}
    </section>
  )
}

export default VaultPanel
