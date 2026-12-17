import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  type CatalogVoiceItem,
  displayVoiceName,
  engineKindLabel,
  genderLabel,
  isVoiceEngineUnconfigured,
} from '../components/voice_picker'
import { formatUserError } from '../err/biz-err'
import { apiFetch, fetchBlobWithPoP } from '../lib/bridge'
import { useAppStore } from '../lib/store'

export interface QuickInitWizardProps {
  onClose: () => void
  onCompleted: () => void
}

interface ReadinessState {
  has_trunk?: boolean
  has_cred?: boolean
  has_provider?: boolean
  has_local_omni?: boolean
  has_realtime?: boolean
  has_route?: boolean
  has_voice?: boolean
  ready?: boolean
  sip_mode?: string
  model_mode?: string
  voice_engine_mode?: string
  engine_mode?: string
}

interface ScanGatewayHit {
  ip: string
  port: number
  transport: string
  user_agent?: string
  vendor_hint?: string
  vendor?: string
  rtt_ms?: number
}

interface ScanProviderHit {
  category: string
  protocol: string
  name: string
  base_url: string
  models?: string[]
  voices?: string[]
  transport?: string
  latency_ms?: number
  reachable?: boolean
}

function wizardOmniTransportLabel(raw?: string): string {
  if (raw === 'ws_realtime') return '实时双向流'
  if (raw === 'http_audio') return '音频分段直入'
  return '自动识别'
}

interface ReverseRegCreated {
  id: string
  name: string
  auth_user: string
  auth_secret: string
  reg_source_addr?: string
}

interface LoopbackLine {
  seq: number
  role: 'assistant' | 'caller'
  text: string
}

interface ExtractedField {
  key: string
  label: string
  value: string
}

interface VoiceDesignCandidate {
  index: number
  preview_wav_b64?: string
  duration_ms?: number
  snr_db?: number
}

const RECOMMENDED_SPEAKER_REFS = ['serena', 'vivian', 'uncle_fu', 'lingguang', 'voxcpm_zh_female'] as const

const PROTOCOL_TO_ENGINE: Record<string, string> = {
  local_voxcpm: 'local_voxcpm',
  local_ming: 'local_ming',
  local_qwen3: 'local_qwen3',
  local_moss: 'local_moss',
  local_tts: 'local_cosy',
  openai_tts: 'openai_tts',
  minimax_tts: 'minimax_cloud',
  bailian_rt: 'bailian_cloud',
  doubao_rt: 'doubao_cloud',
  moss_live: 'moss_cloud',
}

const WIZARD_PROTOCOLS: Array<{ value: string; label: string }> = [
  { value: 'local_omni', label: '本地原生全模态语音' },
  { value: 'openai_compat', label: '标准兼容接口' },
  { value: 'anthropic_compat', label: '对话扩展接口' },
  { value: 'strata_local', label: '本地推理引擎' },
  { value: 'doubao_rt', label: '豆包实时语音' },
  { value: 'bailian_rt', label: '百炼实时语音' },
  { value: 'moss_live', label: 'MOSS 实时语音' },
  { value: 'minimax_tts', label: 'MiniMax 云端语音' },
  { value: 'local_asr', label: '本地语音识别' },
  { value: 'local_tts', label: '本地级联合成' },
  { value: 'local_qwen3', label: '本地千问语音' },
  { value: 'local_moss', label: '本地开源语音' },
  { value: 'local_ming', label: '蚂蚁百灵本地轻量语音' },
  { value: 'local_voxcpm', label: 'VoxCPM2 本地高保真语音' },
  { value: 'openai_tts', label: '标准兼容语音服务' },
]

const WIZARD_DESIGN_ENGINES: Array<{ value: string; label: string }> = [
  { value: 'local_voxcpm', label: 'VoxCPM2 本地高保真语音' },
  { value: 'local_ming', label: '蚂蚁百灵本地轻量语音' },
  { value: 'local_qwen3', label: '本地千问语音' },
  { value: 'local_moss', label: '本地开源语音' },
  { value: 'local_cosy', label: '本地级联合成' },
  { value: 'openai_tts', label: '标准兼容语音服务' },
  { value: 'minimax_cloud', label: 'MiniMax 云端语音' },
  { value: 'bailian_cloud', label: '百炼云端语音' },
  { value: 'doubao_cloud', label: '豆包云端语音' },
  { value: 'moss_cloud', label: 'MOSS 实时语音' },
]

const FALLBACK_CATALOG_PRESETS: CatalogVoiceItem[] = [
  {
    catalog_key: 'local_qwen3:Serena',
    engine_kind: 'local_qwen3',
    speaker_ref: 'Serena',
    name: '知性温婉女声',
    gender: 'female',
    lang: 'zh-CN',
    tags: ['温和', '导办'],
    sample_text: '您好，这里是机构智能语音坐席，很高兴为您服务。',
    engine_ready: true,
  },
  {
    catalog_key: 'local_qwen3:Vivian',
    engine_kind: 'local_qwen3',
    speaker_ref: 'Vivian',
    name: '明快干练女声',
    gender: 'female',
    lang: 'zh-CN',
    tags: ['干练', '通知'],
    sample_text: '您好，向您核实本次预约安排，请问时间是否方便？',
    engine_ready: true,
  },
  {
    catalog_key: 'local_qwen3:Uncle_Fu',
    engine_kind: 'local_qwen3',
    speaker_ref: 'Uncle_Fu',
    name: '沉稳醇厚男声',
    gender: 'male',
    lang: 'zh-CN',
    tags: ['沉稳', '宣讲'],
    sample_text: '您好，关于您咨询的政策办理流程，我为您逐条说明。',
    engine_ready: true,
  },
]

function decodeWavBase64(b64: string): Blob {
  const clean = b64.replace(/^data:audio\/[^;]+;base64,/, '').trim()
  const bin = atob(clean)
  const bytes = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i += 1) {
    bytes[i] = bin.charCodeAt(i)
  }
  return new Blob([bytes], { type: 'audio/wav' })
}

const PACK_TEMPLATES = [
  {
    id: 'gov_hotline',
    name: '政务便民热线',
    summary: '自动接待政策咨询与办事预约，提取办事事项、联系电话与回访时段，内置 10 条高频政务问答。',
  },
  {
    id: 'service_followup',
    name: '客户服务回访',
    summary: '面向已办结工单开展满意度回访，采集评分、改进建议与是否需专员复联，内置 10 条标准回访问答。',
  },
  {
    id: 'campus_repair',
    name: '园区报修受理',
    summary: '登记设施故障位置、故障类型、紧急程度与报修人联系方式，自动生成跟进工单与 10 条物业问答。',
  },
  {
    id: 'notice_confirm',
    name: '通知确认',
    summary: '面向重要通知与活动邀约进行语音确认，自动识别到场意向、人数与改期诉求，内置 10 条常见问答。',
  },
] as const

const STEPS = [
  { num: 1, title: '连接语音线路' },
  { num: 2, title: '绑定模型与语音算力' },
  { num: 3, title: '灌装业务模板' },
  { num: 4, title: '真机语音验收' },
] as const

const CATEGORY_LABELS: Record<string, string> = {
  chat: '对话模型',
  realtime: '实时语音',
  asr: '语音识别',
  tts: '语音合成',
}

function downsampleToPcm16(input: Float32Array, inRate: number, outRate = 8000): ArrayBuffer {
  if (inRate <= outRate) {
    const buf = new ArrayBuffer(input.length * 2)
    const view = new DataView(buf)
    for (let i = 0; i < input.length; i += 1) {
      const s = Math.max(-1, Math.min(1, input[i]))
      view.setInt16(i * 2, s < 0 ? s * 0x8000 : s * 0x7fff, true)
    }
    return buf
  }
  const ratio = inRate / outRate
  const newLen = Math.floor(input.length / ratio)
  const buf = new ArrayBuffer(newLen * 2)
  const view = new DataView(buf)
  for (let i = 0; i < newLen; i += 1) {
    const start = Math.floor(i * ratio)
    const end = Math.min(input.length, Math.floor((i + 1) * ratio))
    let sum = 0
    let count = 0
    for (let j = start; j < end; j += 1) {
      sum += input[j] ?? 0
      count += 1
    }
    const avg = count > 0 ? sum / count : (input[start] ?? 0)
    const s = Math.max(-1, Math.min(1, avg))
    view.setInt16(i * 2, s < 0 ? s * 0x8000 : s * 0x7fff, true)
  }
  return buf
}

export function QuickInitWizard({ onClose, onCompleted }: QuickInitWizardProps) {
  const { session, meta, notify, navigate } = useAppStore()
  const isOnprem = session?.edition === 'onprem'

  const [step, setStep] = useState<1 | 2 | 3 | 4>(1)
  const [readiness, setReadiness] = useState<ReadinessState>({})
  const [stepErr, setStepErr] = useState('')
  const [stepErrNeedsVault, setStepErrNeedsVault] = useState(false)
  const [busy, setBusy] = useState(false)

  // Step 1: Trunks
  const [scanCidr, setScanCidr] = useState('')
  const [gwHits, setGwHits] = useState<ScanGatewayHit[]>([])
  const [revName, setRevName] = useState('弱电井语音网关')
  const [revCreated, setRevCreated] = useState<ReverseRegCreated | null>(null)
  const [revOnlineAddr, setRevOnlineAddr] = useState('')

  // Step 2: Providers
  const [sniffHits, setSniffHits] = useState<ScanProviderHit[]>([])
  const [credCategory, setCredCategory] = useState<'chat' | 'realtime' | 'asr' | 'tts'>('chat')
  const [credProtocol, setCredProtocol] = useState('openai_compat')
  const [credName, setCredName] = useState('主力对话模型')
  const [credBaseUrl, setCredBaseUrl] = useState('')
  const [credModel, setCredModel] = useState('')
  const [credSecret, setCredSecret] = useState('')
  const [omniTransport, setOmniTransport] = useState<'auto' | 'ws_realtime' | 'http_audio'>('auto')
  const [omniVoiceOut, setOmniVoiceOut] = useState<'auto' | 'native_audio' | 'hybrid_tts'>('auto')
  const [omniVoice, setOmniVoice] = useState('Chelsie')
  const [probeSummary, setProbeSummary] = useState('')

  // Step 3: Pack template & voice
  const [selectedPack, setSelectedPack] = useState<string>(PACK_TEMPLATES[0].id)
  const [packAppliedMsg, setPackAppliedMsg] = useState('')
  const [catalogVoices, setCatalogVoices] = useState<CatalogVoiceItem[]>([])
  const [catalogLoading, setCatalogLoading] = useState(false)
  const [selectedVoiceId, setSelectedVoiceId] = useState('')
  const [selectedVoiceName, setSelectedVoiceName] = useState('')
  const [adoptingVoiceKey, setAdoptingVoiceKey] = useState('')
  const [previewAudioKey, setPreviewAudioKey] = useState('')
  const [designOpen, setDesignOpen] = useState(false)
  const [designEngine, setDesignEngine] = useState('local_qwen3')
  const [designEmoAlpha, setDesignEmoAlpha] = useState('0.28')
  const [designCfmSteps, setDesignCfmSteps] = useState('25')
  const [designMingMode, setDesignMingMode] = useState<'attribute' | 'freeform'>('attribute')
  const [boundSpeechEngine, setBoundSpeechEngine] = useState('')
  const [catalogVersion, setCatalogVersion] = useState(0)
  const [designPrompt, setDesignPrompt] = useState('知性亲和的政务导办女声，普通话标准，语速适中，沉稳清晰')
  const [designPreviewText, setDesignPreviewText] = useState('您好，这里是机构智能语音坐席，请问有什么可以帮您？')
  const [designName, setDesignName] = useState('机构定制坐席音色')
  const [designBusy, setDesignBusy] = useState(false)
  const [designToken, setDesignToken] = useState('')
  const [designCandidates, setDesignCandidates] = useState<VoiceDesignCandidate[]>([])
  const [committingIdx, setCommittingIdx] = useState<number | null>(null)
  const previewAudioRef = useRef<HTMLAudioElement | null>(null)
  const previewObjectUrlRef = useRef('')

  // Step 4: Loopback & external dial
  const [verifyMode, setVerifyMode] = useState<'loopback' | 'dial'>('loopback')
  const [loopState, setLoopState] = useState<'idle' | 'connecting' | 'live' | 'ended'>('idle')
  const [loopLines, setLoopLines] = useState<LoopbackLine[]>([])
  const [loopFields, setLoopFields] = useState<ExtractedField[]>([])
  const [loopSealStatus, setLoopSealStatus] = useState('')
  const [dialNumber, setDialNumber] = useState('')
  const [dialRouteId, setDialRouteId] = useState('')
  const [routes, setRoutes] = useState<Array<{ id: string; name: string }>>([])
  const [dialResult, setDialResult] = useState('')

  const wsRef = useRef<WebSocket | null>(null)
  const mediaStreamRef = useRef<MediaStream | null>(null)
  const audioCtxRef = useRef<AudioContext | null>(null)
  const micSourceRef = useRef<MediaStreamAudioSourceNode | null>(null)
  const processorRef = useRef<ScriptProcessorNode | null>(null)
  const silentGainRef = useRef<GainNode | null>(null)
  const nextPlayTimeRef = useRef(0)
  const activeSourcesRef = useRef<Set<AudioBufferSourceNode>>(new Set())
  const hangupTimerRef = useRef<number | null>(null)
  const mountedRef = useRef(true)

  const stopPlaybackQueue = useCallback(() => {
    for (const src of activeSourcesRef.current) {
      try {
        src.onended = null
        src.stop()
        src.disconnect()
      } catch {
        // ignore already stopped source
      }
    }
    activeSourcesRef.current.clear()
    nextPlayTimeRef.current = 0
  }, [])

  const stopMicCapture = useCallback(() => {
    if (processorRef.current) {
      try {
        processorRef.current.onaudioprocess = null
        processorRef.current.disconnect()
      } catch {
        // ignore disconnect error
      }
      processorRef.current = null
    }
    if (micSourceRef.current) {
      try {
        micSourceRef.current.disconnect()
      } catch {
        // ignore disconnect error
      }
      micSourceRef.current = null
    }
    if (silentGainRef.current) {
      try {
        silentGainRef.current.disconnect()
      } catch {
        // ignore disconnect error
      }
      silentGainRef.current = null
    }
    if (mediaStreamRef.current) {
      for (const track of mediaStreamRef.current.getTracks()) {
        track.stop()
      }
      mediaStreamRef.current = null
    }
  }, [])

  const cleanupLoopback = useCallback(() => {
    if (hangupTimerRef.current !== null) {
      window.clearTimeout(hangupTimerRef.current)
      hangupTimerRef.current = null
    }
    stopPlaybackQueue()
    stopMicCapture()
    if (wsRef.current) {
      try {
        wsRef.current.close()
      } catch {
        // ignore close error
      }
      wsRef.current = null
    }
    if (audioCtxRef.current) {
      void audioCtxRef.current.close().catch(() => undefined)
      audioCtxRef.current = null
    }
  }, [stopMicCapture, stopPlaybackQueue])

  const stopVoicePreview = useCallback(() => {
    if (previewAudioRef.current) {
      previewAudioRef.current.onended = null
      previewAudioRef.current.onerror = null
      previewAudioRef.current.pause()
      previewAudioRef.current = null
    }
    if (previewObjectUrlRef.current) {
      URL.revokeObjectURL(previewObjectUrlRef.current)
      previewObjectUrlRef.current = ''
    }
    setPreviewAudioKey('')
  }, [])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      stopVoicePreview()
      cleanupLoopback()
    }
  }, [cleanupLoopback, stopVoicePreview])

  const loadReadiness = useCallback(async () => {
    try {
      const res = await apiFetch<ReadinessState>('GET', '/api/v1/onboarding/readiness', undefined, true)
      if (!mountedRef.current) return
      const hasLocalOmni =
        Boolean(res.has_local_omni) ||
        res.voice_engine_mode === 'local_omni_native' ||
        res.voice_engine_mode === 'local_omni_hybrid' ||
        res.engine_mode === 'local_omni_native' ||
        res.engine_mode === 'local_omni_hybrid'
      const hasCred = Boolean(res.has_cred ?? res.has_provider ?? hasLocalOmni ?? res.has_realtime)
      setReadiness({ ...res, has_cred: hasCred, has_provider: hasCred, has_local_omni: hasLocalOmni })
      if (!res.has_trunk) {
        setStep(1)
      } else if (!hasCred) {
        setStep(2)
      } else if (!res.has_route) {
        setStep(3)
      } else {
        setStep(4)
      }
    } catch {
      // default to step 1 if readiness endpoint unavailable
    }
  }, [])

  useEffect(() => {
    void loadReadiness()
  }, [loadReadiness])

  useEffect(() => {
    if (step !== 4) return
    let cancelled = false
    const loadRoutes = async () => {
      try {
        const res = await apiFetch<{ items?: Array<{ id: string; name: string }>; routes?: Array<{ id: string; name: string }> }>(
          'GET',
          '/api/v1/routes',
          undefined,
          true,
        )
        if (cancelled) return
        const list = res.items ?? res.routes ?? []
        setRoutes(list)
        if (list.length > 0 && !dialRouteId) {
          setDialRouteId(list[0].id)
        }
      } catch {
        // keep routes empty
      }
    }
    void loadRoutes()
    return () => {
      cancelled = true
    }
  }, [step, dialRouteId])

  // Step 1 actions
  const handleScanGateways = async () => {
    setStepErr('')
    setBusy(true)
    try {
      const res = await apiFetch<{
        gateways?: ScanGatewayHit[]
        hits?: ScanGatewayHit[]
        items?: ScanGatewayHit[]
      }>(
        'POST',
        '/api/v1/trunks/scan',
        { cidr: scanCidr.trim() || undefined },
        true,
      )
      const hits = res.gateways ?? res.hits ?? res.items ?? []
      setGwHits(hits)
      if (hits.length === 0) {
        notify('扫描完成', '当前网段暂未发现应答语音网关，可使用反向注册或先开启内网试拨', 'info')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '扫描局域网语音网关失败，请核对网段后重试'))
    } finally {
      setBusy(false)
    }
  }

  const handleAdoptGateway = async (hit: ScanGatewayHit) => {
    setStepErr('')
    setBusy(true)
    try {
      const vendorLabel = hit.vendor_hint || hit.vendor
      await apiFetch(
        'POST',
        '/api/v1/trunks',
        {
          name: vendorLabel ? `${vendorLabel} (${hit.ip})` : `内网网关 ${hit.ip}`,
          mode: 'static',
          host: hit.ip,
          port: hit.port || 5060,
          transport: hit.transport || 'udp',
          enabled: true,
        },
        true,
      )
      setReadiness((prev) => ({ ...prev, has_trunk: true }))
      notify('语音网关已纳管', `已接入 ${hit.ip}:${hit.port}`, 'success')
      setStep(2)
    } catch (err) {
      setStepErr(formatUserError(err, '保存语音网关失败，请检查线路托管权限或参数'))
    } finally {
      setBusy(false)
    }
  }

  const handleGenerateReverseReg = async () => {
    setStepErr('')
    setBusy(true)
    try {
      const res = await apiFetch<{
        id?: string
        name?: string
        auth_user?: string
        auth_secret?: string
        reg_source_addr?: string
        trunk?: { id?: string; name?: string; auth_user?: string; reg_source_addr?: string }
      }>(
        'POST',
        '/api/v1/trunks',
        {
          name: revName.trim() || '弱电井语音网关',
          mode: 'reverse_reg',
          transport: 'udp',
          enabled: true,
        },
        true,
      )
      setRevCreated({
        id: res.trunk?.id ?? res.id ?? '',
        name: res.trunk?.name ?? res.name ?? (revName.trim() || '弱电井语音网关'),
        auth_user: res.auth_user ?? res.trunk?.auth_user ?? '',
        auth_secret: res.auth_secret ?? '',
        reg_source_addr: res.trunk?.reg_source_addr ?? res.reg_source_addr,
      })
      setReadiness((prev) => ({ ...prev, has_trunk: true }))
      notify('已生成反向注册凭据', '请将账号与密码填入语音网关，密钥仅本次展示', 'success')
    } catch (err) {
      setStepErr(formatUserError(err, '生成反向注册凭据失败，请稍后重试'))
    } finally {
      setBusy(false)
    }
  }

  const handleRefreshReverseReg = async () => {
    if (!revCreated) return
    setStepErr('')
    try {
      const res = await apiFetch<{
        items?: Array<{ id: string; reg_source_addr?: string }>
        trunks?: Array<{ id: string; reg_source_addr?: string }>
      }>('GET', '/api/v1/trunks', undefined, true)
      const list = res.items ?? res.trunks ?? []
      const match = list.find((t) => t.id === revCreated.id)
      if (match?.reg_source_addr) {
        setRevOnlineAddr(match.reg_source_addr)
        notify('网关已成功注册上线', `检测到网关来源地址 ${match.reg_source_addr}`, 'success')
      } else {
        notify('暂未检测到网关注册', '请在网关填写完注册信息后再次点击刷新', 'info')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '查询网关注册状态失败'))
    }
  }

  // Step 2 actions
  const handleSniffProviders = async () => {
    setStepErr('')
    setBusy(true)
    try {
      const res = await apiFetch<{ endpoints?: ScanProviderHit[]; items?: ScanProviderHit[] }>(
        'POST',
        '/api/v1/providers/scan',
        {},
        true,
      )
      const list = res.endpoints ?? res.items ?? []
      setSniffHits(list)
      if (list.length === 0) {
        notify('探测完成', '暂未发现本机算力端口，可在下方直接填写云端或内网模型地址', 'info')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '探测本机算力服务失败'))
    } finally {
      setBusy(false)
    }
  }

  const handleBindSniffed = async (ep: ScanProviderHit) => {
    setStepErr('')
    setBusy(true)
    try {
      const isLocalOmni = ep.protocol === 'local_omni'
      const resolvedTransport =
        ep.transport === 'ws_realtime' || ep.transport === 'http_audio' ? ep.transport : omniTransport
      await apiFetch(
        'POST',
        '/api/v1/creds',
        {
          category: isLocalOmni ? 'realtime' : ep.category,
          protocol: ep.protocol,
          name: ep.name,
          base_url: ep.base_url,
          model_name: ep.models?.[0] ?? '',
          auth_scheme: 'none',
          extra_cfg: isLocalOmni
            ? {
                transport: resolvedTransport,
                voice_out: omniVoiceOut,
                omni_voice: omniVoice.trim() || 'Chelsie',
              }
            : undefined,
          is_default: true,
          enabled: true,
        },
        true,
      )
      setReadiness((prev) => ({
        ...prev,
        has_cred: true,
        has_provider: true,
        has_local_omni: isLocalOmni ? true : prev.has_local_omni,
      }))
      const mappedEngine = PROTOCOL_TO_ENGINE[ep.protocol]
      if (mappedEngine) {
        setBoundSpeechEngine(mappedEngine)
        setDesignEngine(mappedEngine)
        setCatalogVersion((v) => v + 1)
      }
      if (isLocalOmni) {
        notify('本地原生全模态语音已就绪', `${ep.name} 已设为默认引擎，无需配置独立语音识别通道`, 'success')
      } else {
        notify('算力通道已绑定', `${ep.name} 已设为默认通道`, 'success')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '绑定算力通道失败'))
    } finally {
      setBusy(false)
    }
  }

  const handleTestProvider = async () => {
    setStepErr('')
    setProbeSummary('')
    if (!credBaseUrl.trim()) {
      setStepErr('请填写模型服务地址后再测速')
      return
    }
    setBusy(true)
    try {
      const isLocalOmni = credProtocol === 'local_omni'
      const res = await apiFetch<{ ok?: boolean; first_token_ms?: number; latency_ms?: number; detail?: string }>(
        'POST',
        '/api/v1/providers/test',
        {
          category: isLocalOmni ? 'realtime' : credCategory,
          protocol: credProtocol,
          base_url: credBaseUrl.trim(),
          model_name: credModel.trim(),
          auth_scheme: credSecret.trim() ? 'bearer' : 'none',
          secret: credSecret.trim() || undefined,
          extra_cfg: isLocalOmni
            ? {
                transport: omniTransport,
                voice_out: omniVoiceOut,
                omni_voice: omniVoice.trim() || 'Chelsie',
              }
            : undefined,
        },
        true,
      )
      const ms = res.first_token_ms ?? res.latency_ms ?? 0
      if (res.ok) {
        setProbeSummary(
          isLocalOmni
            ? `全模态连通正常 · ${wizardOmniTransportLabel(omniTransport)} · 首包响应 ${ms} 毫秒`
            : `连通正常 · 首包响应 ${ms} 毫秒`,
        )
      } else {
        setStepErr(res.detail || '通道探测未通过，请核对地址、模型名称与密钥')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '模型通道测速失败，请核对地址与密钥'))
    } finally {
      setBusy(false)
    }
  }

  const handleSaveProvider = async () => {
    setStepErr('')
    if (!credBaseUrl.trim()) {
      setStepErr('请填写模型服务地址')
      return
    }
    setBusy(true)
    try {
      const isLocalOmni = credProtocol === 'local_omni'
      await apiFetch(
        'POST',
        '/api/v1/creds',
        {
          category: isLocalOmni ? 'realtime' : credCategory,
          protocol: credProtocol,
          name: credName.trim() || (isLocalOmni ? '本地原生全模态语音' : `${CATEGORY_LABELS[credCategory]}通道`),
          base_url: credBaseUrl.trim(),
          model_name: credModel.trim(),
          auth_scheme: credSecret.trim() ? 'bearer' : 'none',
          secret: credSecret.trim() || undefined,
          extra_cfg: isLocalOmni
            ? {
                transport: omniTransport,
                voice_out: omniVoiceOut,
                omni_voice: omniVoice.trim() || 'Chelsie',
              }
            : undefined,
          is_default: true,
          enabled: true,
        },
        true,
      )
      setCredSecret('')
      setReadiness((prev) => ({
        ...prev,
        has_cred: true,
        has_provider: true,
        has_local_omni: isLocalOmni ? true : prev.has_local_omni,
      }))
      const mappedEngine = PROTOCOL_TO_ENGINE[credProtocol]
      if (mappedEngine) {
        setBoundSpeechEngine(mappedEngine)
        setDesignEngine(mappedEngine)
        setCatalogVersion((v) => v + 1)
      }
      notify(
        isLocalOmni ? '本地原生全模态语音已加密保存' : '模型通道已加密保存',
        isLocalOmni ? '免独立语音识别链路已就绪，可直接进入下一步' : '已设为当前默认通道',
        'success',
      )
      setStep(3)
    } catch (err) {
      setStepErr(formatUserError(err, '保存模型通道失败，请核对配置后重试'))
    } finally {
      setBusy(false)
    }
  }

  useEffect(() => {
    if (step !== 3) return
    let cancelled = false
    const loadCatalog = async () => {
      setCatalogLoading(true)
      try {
        const res = await apiFetch<{
          items?: CatalogVoiceItem[]
          voices?: CatalogVoiceItem[]
          catalog?: CatalogVoiceItem[]
        }>('GET', '/api/v1/voices/catalog?engine=all', undefined, true)
        if (cancelled) return
        const list = res.items ?? res.voices ?? res.catalog ?? []
        setCatalogVoices(list.length > 0 ? list : FALLBACK_CATALOG_PRESETS)
      } catch {
        if (!cancelled) setCatalogVoices(FALLBACK_CATALOG_PRESETS)
      } finally {
        if (!cancelled) setCatalogLoading(false)
      }
    }
    void loadCatalog()
    return () => {
      cancelled = true
    }
  }, [step, catalogVersion])

  const recommendedPresets = useMemo(() => {
    const src = catalogVoices.length > 0 ? catalogVoices : FALLBACK_CATALOG_PRESETS
    const picked: CatalogVoiceItem[] = []
    if (boundSpeechEngine) {
      for (const item of src) {
        if (picked.length >= 2) break
        if (item.engine_kind === boundSpeechEngine && !picked.some((p) => p.catalog_key === item.catalog_key)) {
          picked.push(item)
        }
      }
    }
    for (const ref of RECOMMENDED_SPEAKER_REFS) {
      const hit = src.find((item) => item.speaker_ref.toLowerCase() === ref)
      if (hit && !picked.some((p) => p.catalog_key === hit.catalog_key)) picked.push(hit)
    }
    for (const item of src) {
      if (picked.length >= 6) break
      if (item.engine_ready && !picked.some((p) => p.catalog_key === item.catalog_key)) {
        picked.push(item)
      }
    }
    for (const item of src) {
      if (picked.length >= 3) break
      if (!picked.some((p) => p.catalog_key === item.catalog_key)) {
        picked.push(item)
      }
    }
    return picked.slice(0, 6)
  }, [catalogVoices, boundSpeechEngine])

  const playPreviewBlob = useCallback(
    async (key: string, blob: Blob) => {
      stopVoicePreview()
      if (!mountedRef.current) return
      const url = URL.createObjectURL(blob)
      previewObjectUrlRef.current = url
      const audio = new Audio(url)
      previewAudioRef.current = audio
      setPreviewAudioKey(key)
      audio.onended = () => {
        if (mountedRef.current) stopVoicePreview()
      }
      audio.onerror = () => {
        if (mountedRef.current) {
          stopVoicePreview()
          setStepErr('浏览器未能播放试听音频，请检查扬声器设置')
        }
      }
      await audio.play()
    },
    [stopVoicePreview],
  )

  const handlePreviewPreset = async (item: CatalogVoiceItem) => {
    const key = `preset:${item.catalog_key}`
    if (previewAudioKey === key) {
      stopVoicePreview()
      return
    }
    setStepErr('')
    setStepErrNeedsVault(false)
    setPreviewAudioKey(`loading:${key}`)
    try {
      const { blob } = await fetchBlobWithPoP('POST', '/api/v1/voices/catalog/preview', {
        engine_kind: item.engine_kind,
        speaker_ref: item.speaker_ref,
        text: item.sample_text || '您好，这里是机构智能语音坐席，很高兴为您服务。',
      })
      await playPreviewBlob(key, blob)
    } catch (err) {
      stopVoicePreview()
      setStepErrNeedsVault(isVoiceEngineUnconfigured(err) || item.engine_ready === false)
      setStepErr(formatUserError(err, '预置音色试听失败，请确认语音引擎已就绪'))
    }
  }

  const handleAdoptWizardPreset = async (item: CatalogVoiceItem) => {
    const labelName = displayVoiceName(item.name, item.speaker_ref)
    setStepErr('')
    setStepErrNeedsVault(false)
    if (item.adopted_voice_id) {
      setSelectedVoiceId(item.adopted_voice_id)
      setSelectedVoiceName(labelName)
      notify('已选择坐席声音', `${labelName} 将自动用于第 4 步回环试拨`, 'success')
      return
    }
    setAdoptingVoiceKey(item.catalog_key)
    try {
      const res = await apiFetch<{ id?: string; voice?: { id?: string; name?: string } }>(
        'POST',
        '/api/v1/voices/adopt-preset',
        {
          engine_kind: item.engine_kind,
          speaker_ref: item.speaker_ref,
          name: labelName,
          gender: item.gender ?? 'female',
          lang: item.lang ?? 'zh-CN',
          tags: item.tags ?? [],
          target_model: item.target_model ?? '',
          preview_text: item.sample_text ?? '您好，这里是机构智能语音坐席，很高兴为您服务。',
        },
        true,
      )
      const vid = res.id ?? res.voice?.id ?? ''
      if (vid) {
        setSelectedVoiceId(vid)
        setSelectedVoiceName(res.voice?.name ?? labelName)
        setCatalogVoices((prev) =>
          prev.map((c) => (c.catalog_key === item.catalog_key ? { ...c, adopted_voice_id: vid } : c)),
        )
        notify('官方预置音色已选用', `${labelName} 将用于第 4 步真机回环试拨`, 'success')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '选用官方预置音色失败，请稍后重试'))
    } finally {
      setAdoptingVoiceKey('')
    }
  }

  const handleGenerateDesign = async () => {
    setStepErr('')
    setStepErrNeedsVault(false)
    if (!designPrompt.trim()) {
      setStepErr('请填写音色风格描述后再生成候选声音')
      return
    }
    setDesignBusy(true)
    setDesignCandidates([])
    setDesignToken('')
    try {
      const metaPayload: Record<string, unknown> = {}
      if (designEngine === 'openai_tts') {
        const alpha = Number(designEmoAlpha)
        const steps = Number(designCfmSteps)
        if (Number.isFinite(alpha) && alpha > 0) metaPayload.emo_alpha = alpha
        if (Number.isFinite(steps) && steps > 0) metaPayload.cfm_steps = Math.round(steps)
      }
      if (designEngine === 'local_ming' && designMingMode === 'freeform') {
        metaPayload.ming_mode = 'freeform'
      }
      const res = await apiFetch<{
        design_token?: string
        candidates?: VoiceDesignCandidate[]
      }>(
        'POST',
        '/api/v1/voices/design',
        {
          engine_kind: designEngine,
          voice_prompt: designEngine === 'local_ming' && designMingMode === 'freeform' ? '' : designPrompt.trim(),
          preview_text: designPreviewText.trim() || '您好，这里是机构智能语音坐席，请问有什么可以帮您？',
          lang: 'zh-CN',
          candidates: 3,
          meta: Object.keys(metaPayload).length > 0 ? metaPayload : undefined,
        },
        true,
      )
      setDesignToken(res.design_token ?? '')
      setDesignCandidates(res.candidates ?? [])
      if (!res.candidates || res.candidates.length === 0) {
        setStepErr('未生成可用候选声音，请调整描述或切换音色引擎后重试')
      }
    } catch (err) {
      setStepErrNeedsVault(isVoiceEngineUnconfigured(err))
      setStepErr(formatUserError(err, '生成定制声音失败，请确认音色设计引擎已就绪'))
    } finally {
      setDesignBusy(false)
    }
  }

  const handlePreviewDesignCandidate = async (cand: VoiceDesignCandidate) => {
    const key = `design:${cand.index}`
    if (previewAudioKey === key) {
      stopVoicePreview()
      return
    }
    if (!cand.preview_wav_b64) {
      setStepErr('该候选条目未包含可播放音频')
      return
    }
    setStepErr('')
    try {
      const blob = decodeWavBase64(cand.preview_wav_b64)
      await playPreviewBlob(key, blob)
    } catch (err) {
      stopVoicePreview()
      setStepErr(formatUserError(err, '无法解码候选音色试听音频'))
    }
  }

  const handleCommitDesignCandidate = async (cand: VoiceDesignCandidate) => {
    if (!designToken) {
      setStepErr('设计会话已失效，请重新生成候选声音')
      return
    }
    setStepErr('')
    setCommittingIdx(cand.index)
    try {
      const res = await apiFetch<{ id?: string; voice?: { id?: string; name?: string } }>(
        'POST',
        '/api/v1/voices/design/commit',
        {
          design_token: designToken,
          candidate_index: cand.index,
          name: designName.trim() || '机构定制坐席音色',
          preview_text: designPreviewText.trim() || '您好，这里是机构智能语音坐席，请问有什么可以帮您？',
        },
        true,
      )
      const vid = res.id ?? res.voice?.id ?? ''
      const vname = res.voice?.name ?? (designName.trim() || '机构定制坐席音色')
      if (vid) {
        setSelectedVoiceId(vid)
        setSelectedVoiceName(vname)
        setDesignOpen(false)
        notify('专属声音已定稿保存', `${vname} 将直接用于第 4 步真机回环试拨`, 'success')
      }
    } catch (err) {
      setStepErr(formatUserError(err, '保存定制声音失败，请稍后重试'))
    } finally {
      setCommittingIdx(null)
    }
  }

  // Step 3 action
  const handleApplyPack = async () => {
    setStepErr('')
    setBusy(true)
    try {
      const payload: Record<string, unknown> = { pack_id: selectedPack }
      if (selectedVoiceId) {
        payload.voice_id = selectedVoiceId
      }
      const res = await apiFetch<{
        applied?: boolean
        route?: { id?: string; name?: string }
        route_id?: string
        route_name?: string
        kb_chunks?: number
        schema_fields?: number | Array<unknown>
      }>('POST', '/api/v1/onboarding/quick-route', payload, true)
      const tpl = PACK_TEMPLATES.find((p) => p.id === selectedPack)
      const resolvedRouteId = res.route_id ?? res.route?.id ?? ''
      const fieldCount = Array.isArray(res.schema_fields)
        ? res.schema_fields.length
        : typeof res.schema_fields === 'number'
          ? res.schema_fields
          : 5
      setPackAppliedMsg(
        `已完成「${tpl?.name ?? selectedPack}」开箱装配：默认音色、人设问候、${fieldCount} 项采集字段、${res.kb_chunks ?? 10} 条问答知识库与激活路由均已就绪。`,
      )
      if (resolvedRouteId) setDialRouteId(resolvedRouteId)
      setReadiness((prev) => ({ ...prev, has_route: true, has_voice: true }))
      notify('业务模板装配完成', '可立即进入第 4 步开展真机语音验收', 'success')
      setStep(4)
    } catch (err) {
      setStepErr(formatUserError(err, '业务模板灌装失败，请稍后重试'))
    } finally {
      setBusy(false)
    }
  }

  // Step 4 actions: Loopback mic call
  const handleStartLoopback = async () => {
    setStepErr('')
    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
      setStepErr('当前环境不支持麦克风采集，请改用安全加密地址或桌面客户端')
      return
    }
    cleanupLoopback()
    setLoopLines([])
    setLoopFields([])
    setLoopSealStatus('')
    setLoopState('connecting')
    try {
      const ticketRes = await apiFetch<{ ticket?: string; expires_in?: number }>(
        'POST',
        '/api/v1/calls/loopback/ticket',
        { route_id: dialRouteId },
        true,
      )
      const ticket = ticketRes.ticket?.trim() ?? ''
      if (!ticket) {
        setLoopState('idle')
        setStepErr('未能签发回环试拨票据，请确认会话有效后重试')
        return
      }

      const stream = await navigator.mediaDevices.getUserMedia({ audio: true })
      mediaStreamRef.current = stream

      const AudioCtx = window.AudioContext || (window as unknown as { webkitAudioContext: typeof AudioContext }).webkitAudioContext
      const ctx = new AudioCtx()
      audioCtxRef.current = ctx
      nextPlayTimeRef.current = 0
      if (ctx.state === 'suspended') {
        await ctx.resume()
      }

      const base = meta?.serverUrl || (typeof window !== 'undefined' ? window.location.origin : 'https://127.0.0.1:8443')
      const wsBase = base.replace(/^http/i, 'ws').replace(/\/$/, '')
      const wsUrl = `${wsBase}/api/v1/calls/loopback/ws?loopback_ticket=${encodeURIComponent(ticket)}&route_id=${encodeURIComponent(dialRouteId)}&sample_rate=8000`
      const ws = new WebSocket(wsUrl)
      ws.binaryType = 'arraybuffer'
      wsRef.current = ws

      ws.onopen = () => {
        setLoopState('live')
        const src = ctx.createMediaStreamSource(stream)
        const proc = ctx.createScriptProcessor(4096, 1, 1)
        const silentGain = ctx.createGain()
        silentGain.gain.value = 0
        proc.onaudioprocess = (ev) => {
          if (ws.readyState !== WebSocket.OPEN) return
          const ch = ev.inputBuffer.getChannelData(0)
          ws.send(downsampleToPcm16(ch, ctx.sampleRate, 8000))
        }
        src.connect(proc)
        proc.connect(silentGain)
        silentGain.connect(ctx.destination)
        micSourceRef.current = src
        processorRef.current = proc
        silentGainRef.current = silentGain
      }

      ws.onmessage = (ev) => {
        if (typeof ev.data === 'string') {
          try {
            const msg = JSON.parse(ev.data) as {
              type?: string
              role?: string
              text?: string
              seq?: number
              seal_status?: string
              fields?: ExtractedField[] | Record<string, unknown>
            }
            if (msg.type === 'barge_in' || msg.type === 'vad.barge_in' || msg.type === 'clear') {
              stopPlaybackQueue()
            } else if (msg.type === 'utterance' && msg.text) {
              setLoopLines((prev) => [
                ...prev,
                {
                  seq: msg.seq ?? prev.length + 1,
                  role: msg.role === 'caller' ? 'caller' : 'assistant',
                  text: msg.text || '',
                },
              ])
            } else if (msg.type === 'summary' || msg.type === 'ended') {
              if (Array.isArray(msg.fields)) {
                setLoopFields(msg.fields)
              } else if (msg.fields && typeof msg.fields === 'object') {
                const normalized = Object.entries(msg.fields)
                  .filter(([, v]) => v !== null && v !== undefined && String(v).trim() !== '')
                  .map(([k, v]) => ({ key: k, label: k, value: String(v) }))
                setLoopFields(normalized)
              }
              if (msg.seal_status) setLoopSealStatus(msg.seal_status)
              setLoopState('ended')
              cleanupLoopback()
            }
          } catch {
            // ignore non-json control frames
          }
          return
        }
        if (ev.data instanceof ArrayBuffer && ev.data.byteLength >= 2 && audioCtxRef.current) {
          const playCtx = audioCtxRef.current
          const sampleCount = Math.floor(ev.data.byteLength / 2)
          if (sampleCount <= 0) return
          const int16 = new Int16Array(ev.data, 0, sampleCount)
          const audioBuf = playCtx.createBuffer(1, sampleCount, 8000)
          const channel = audioBuf.getChannelData(0)
          for (let i = 0; i < sampleCount; i += 1) {
            channel[i] = int16[i] / 32768
          }
          const player = playCtx.createBufferSource()
          player.buffer = audioBuf
          player.connect(playCtx.destination)
          const startAt = Math.max(playCtx.currentTime + 0.01, nextPlayTimeRef.current)
          nextPlayTimeRef.current = startAt + audioBuf.duration
          activeSourcesRef.current.add(player)
          player.onended = () => {
            activeSourcesRef.current.delete(player)
          }
          player.start(startAt)
        }
      }

      ws.onerror = () => {
        setStepErr('回环语音通道连接异常，请检查网络或模型语音配置后重试')
        setLoopState('idle')
        cleanupLoopback()
      }

      ws.onclose = () => {
        setLoopState((prev) => (prev === 'live' ? 'ended' : prev))
        cleanupLoopback()
      }
    } catch (err) {
      cleanupLoopback()
      setLoopState('idle')
      setStepErr(formatUserError(err, '无法开启麦克风回环试拨，请确认浏览器已授予麦克风权限'))
    }
  }

  const handleBargeIn = () => {
    stopPlaybackQueue()
    if (wsRef.current?.readyState === WebSocket.OPEN) {
      wsRef.current.send(JSON.stringify({ type: 'barge_in' }))
    }
  }

  const handleHangupLoopback = () => {
    stopPlaybackQueue()
    stopMicCapture()
    if (wsRef.current?.readyState === WebSocket.OPEN) {
      wsRef.current.send(JSON.stringify({ type: 'hangup' }))
      if (hangupTimerRef.current !== null) {
        window.clearTimeout(hangupTimerRef.current)
      }
      hangupTimerRef.current = window.setTimeout(() => {
        cleanupLoopback()
        setLoopState('ended')
      }, 2500)
      return
    }
    cleanupLoopback()
    setLoopState('ended')
  }

  const handleExternalDial = async () => {
    setStepErr('')
    setDialResult('')
    if (!dialNumber.trim()) {
      setStepErr('请输入需要试拨的手机号或内网分机号')
      return
    }
    setBusy(true)
    try {
      await apiFetch(
        'POST',
        '/api/v1/calls/dial',
        {
          callee: dialNumber.trim(),
          route_id: dialRouteId || undefined,
        },
        true,
      )
      setDialResult(`已向 ${dialNumber.trim()} 发起验收呼叫，请注意接听`)
      notify('外呼试拨已发起', `目标号码 ${dialNumber.trim()}`, 'success')
    } catch (err) {
      setStepErr(formatUserError(err, '发起外呼试拨失败，请确认语音线路已就绪'))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div
      data-testid="quick-init-wizard"
      className="fixed inset-0 z-40 flex items-center justify-center bg-[#0a0a0a]/75 p-4 backdrop-blur-md"
    >
      <div className="flex max-h-[90vh] w-full max-w-3xl flex-col overflow-hidden rounded-2xl border border-white/[0.16] bg-[#171717]/95 shadow-2xl">
        <div className="flex items-center justify-between border-b border-white/[0.09] px-6 py-4">
          <div>
            <h2 className="text-base font-semibold text-white">首次开通引导向导</h2>
            <p className="text-xs text-[#9b9b9b]">四步完成线路接入、算力绑定、业务模板装配与真机语音验收</p>
          </div>
          <button
            type="button"
            onClick={() => {
              cleanupLoopback()
              onClose()
            }}
            className="rounded-lg border border-white/[0.16] px-3 py-1.5 text-xs text-[#c4c4c4] hover:bg-white/[0.08]"
          >
            稍后继续
          </button>
        </div>

        <div className="grid grid-cols-4 gap-2 border-b border-white/[0.09] bg-[#0a0a0a]/50 px-6 py-3 text-xs">
          {STEPS.map((s) => {
            const done =
              (s.num === 1 && readiness.has_trunk) ||
              (s.num === 2 && (readiness.has_cred ?? readiness.has_provider ?? readiness.has_local_omni)) ||
              (s.num === 3 && readiness.has_route) ||
              (s.num === 4 && loopState === 'ended')
            const active = step === s.num
            return (
              <button
                key={s.num}
                type="button"
                onClick={() => {
                  setStepErr('')
                  setStepErrNeedsVault(false)
                  setStep(s.num)
                }}
                className={`flex items-center gap-2 rounded-xl border px-3 py-2 text-left transition ${
                  active
                    ? 'border-sky-400/60 bg-[#81ff07]/10 text-black font-semibold'
                    : done
                      ? 'border-emerald-400/30 bg-emerald-500/10 text-emerald-200'
                      : 'border-white/[0.09] bg-white/[0.03] text-[#9b9b9b] hover:bg-white/[0.06]'
                }`}
              >
                <span className="flex h-5 w-5 shrink-0 items-center justify-center rounded-full bg-white/10 text-[11px] font-semibold">
                  {done ? '✓' : s.num}
                </span>
                <span className="truncate font-medium">{s.title}</span>
              </button>
            )
          })}
        </div>

        <div className="flex-1 space-y-4 overflow-y-auto px-6 py-5 text-xs">
          {stepErr && (
            <div
              role="alert"
              className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-rose-500/30 bg-rose-500/10 px-3.5 py-2.5 text-rose-200"
            >
              <span>{stepErr}</span>
              {stepErrNeedsVault && (
                <div className="flex flex-wrap items-center gap-2">
                  <button
                    type="button"
                    onClick={() => {
                      setStepErr('')
                      setStepErrNeedsVault(false)
                      setStep(2)
                    }}
                    className="rounded-lg border border-sky-300/40 bg-sky-400/15 px-2.5 py-1 text-[11px] font-medium text-white hover:bg-sky-400/25"
                  >
                    返回第 2 步配置引擎
                  </button>
                  <button
                    type="button"
                    onClick={() => {
                      onClose()
                      navigate('/admin/speech')
                    }}
                    className="rounded-lg border border-amber-300/40 bg-amber-400/15 px-2.5 py-1 text-[11px] font-medium text-amber-100 hover:bg-amber-400/25"
                  >
                    前往配置模型与语音引擎
                  </button>
                </div>
              )}
            </div>
          )}

          {step === 1 && (
            <div className="space-y-4">
              {isOnprem && (
                <div className="space-y-3 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4">
                  <div className="flex items-center justify-between">
                    <div>
                      <div className="font-semibold text-white">局域网语音网关按需扫描</div>
                      <div className="text-[11px] text-[#9b9b9b]">仅在您点击时探测内网常见语音端口，自动识别网关品牌并一键纳管</div>
                    </div>
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void handleScanGateways()}
                      className="rounded-lg bg-[#81ff07] px-3 py-1.5 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                    >
                      {busy ? '扫描中...' : '扫描局域网网关'}
                    </button>
                  </div>

                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">指定私有网段（留空则自动识别本机所在网段）</FieldLabel>
                    <input
                      aria-label="指定私有网段"
                      value={scanCidr}
                      onChange={(e) => setScanCidr(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>

                  {gwHits.length > 0 && (
                    <div className="space-y-1.5">
                      {gwHits.map((hit) => (
                        <div
                          key={`${hit.ip}-${hit.port}`}
                          className="flex items-center justify-between rounded-lg border border-white/[0.09] bg-white/[0.03] px-3 py-2"
                        >
                          <div>
                            <div className="font-medium text-white">
                              {hit.vendor_hint || hit.vendor || '标准语音网关'} · {hit.ip}:{hit.port}
                            </div>
                            <div className="text-[11px] text-[#9b9b9b]">
                              传输协议 {hit.transport.toUpperCase()} · 延迟 {hit.rtt_ms ?? 0} 毫秒
                            </div>
                          </div>
                          <button
                            type="button"
                            disabled={busy}
                            onClick={() => void handleAdoptGateway(hit)}
                            className="rounded-lg bg-emerald-600 px-3 py-1 font-medium text-white hover:bg-emerald-500"
                          >
                            一键纳管
                          </button>
                        </div>
                      ))}
                    </div>
                  )}
                </div>
              )}

              <div className="space-y-3 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4">
                <div className="font-semibold text-white">动态地址网关反向注册</div>
                <p className="text-[11px] text-[#9b9b9b]">
                  适用于弱电井动态地址语音网关：一键生成专属注册账号与高强度密码，网关主动注册后自动锁定回程地址。
                </p>
                <div className="flex items-end gap-3">
                  <Field className="flex flex-1 flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">线路显示名称</FieldLabel>
                    <input
                      aria-label="线路显示名称"
                      value={revName}
                      onChange={(e) => setRevName(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleGenerateReverseReg()}
                    className="h-9 rounded-lg bg-indigo-600 px-3.5 font-medium text-white hover:brightness-105 disabled:opacity-50"
                  >
                    生成反向注册凭据
                  </button>
                </div>

                {revCreated && (
                  <div className="space-y-2 rounded-lg border border-emerald-400/30 bg-emerald-500/10 p-3 text-emerald-100">
                    <div className="font-medium">已生成反向注册凭据（密钥仅本次展示，请立即复制填入网关）</div>
                    <div className="grid grid-cols-2 gap-2 font-mono text-[11px]">
                      <div>注册账号：{revCreated.auth_user}</div>
                      <div>注册密码：{revCreated.auth_secret}</div>
                    </div>
                    <div className="flex items-center justify-between pt-1">
                      <span className="text-[11px] text-emerald-200">
                        {revOnlineAddr ? `已上线：${revOnlineAddr}` : '等待语音网关发起注册...'}
                      </span>
                      <button
                        type="button"
                        onClick={() => void handleRefreshReverseReg()}
                        className="rounded border border-emerald-400/40 px-2.5 py-1 text-[11px] hover:bg-emerald-500/20"
                      >
                        刷新注册状态
                      </button>
                    </div>
                  </div>
                )}
              </div>

              <div className="flex items-center justify-between rounded-xl border border-amber-400/25 bg-amber-500/10 p-3.5">
                <div className="text-amber-100">
                  运营商外线尚未到位？可先跳过外线配置，稍后在第 4 步直接使用本机麦克风完成真机回环试拨验收。
                </div>
                <button
                  type="button"
                  onClick={() => setStep(2)}
                  className="shrink-0 rounded-lg border border-amber-300/40 bg-amber-500/20 px-3 py-1.5 font-medium text-amber-100 hover:bg-amber-500/30"
                >
                  暂选内网回环试拨
                </button>
              </div>
            </div>
          )}

          {step === 2 && (
            <div className="space-y-4">
              {isOnprem && (
                <div className="space-y-3 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4">
                  <div className="flex items-center justify-between">
                    <div>
                      <div className="font-semibold text-white">一键嗅探本机与内网算力服务</div>
                      <div className="text-[11px] text-[#9b9b9b]">自动发现本地原生全模态语音、对话推理、语音识别与语音合成端口并拉取可用模型清单</div>
                    </div>
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void handleSniffProviders()}
                      className="rounded-lg bg-[#81ff07] px-3 py-1.5 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                    >
                      {busy ? '探测中...' : '嗅探本地算力'}
                    </button>
                  </div>

                  {sniffHits.length > 0 && (
                    <div className="space-y-1.5">
                      {sniffHits.map((ep) => {
                        const isOmniHit = ep.protocol === 'local_omni'
                        return (
                          <div
                            key={`${ep.category}-${ep.protocol}-${ep.base_url}`}
                            className="flex items-center justify-between rounded-lg border border-white/[0.09] bg-white/[0.03] px-3 py-2"
                          >
                            <div>
                              <div className="flex flex-wrap items-center gap-1.5 font-medium text-white">
                                <span>
                                  {ep.name} · {isOmniHit ? '本地原生全模态语音' : (CATEGORY_LABELS[ep.category] ?? ep.category)}
                                </span>
                                {isOmniHit && (
                                  <span className="rounded-full border border-emerald-400/35 bg-emerald-500/15 px-1.5 py-0.5 text-[10px] text-emerald-200">
                                    免独立语音识别 · {wizardOmniTransportLabel(ep.transport)}
                                  </span>
                                )}
                              </div>
                              <div className="font-mono text-[11px] text-[#9b9b9b]">
                                {ep.base_url} · {ep.latency_ms ?? 0} 毫秒
                              </div>
                            </div>
                            <button
                              type="button"
                              disabled={busy}
                              onClick={() => void handleBindSniffed(ep)}
                              className="rounded-lg bg-emerald-600 px-3 py-1 font-medium text-white hover:bg-emerald-500"
                            >
                              一键绑定
                            </button>
                          </div>
                        )
                      })}
                    </div>
                  )}
                </div>
              )}

              <div className="space-y-3 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4">
                <div className="font-semibold text-white">手工接入模型或语音通道</div>
                <div className="grid grid-cols-2 gap-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">通道类型</FieldLabel>
                    <select
                      aria-label="通道类型"
                      value={credCategory}
                      onChange={(e) => setCredCategory(e.target.value as 'chat' | 'realtime' | 'asr' | 'tts')}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    >
                      <option value="chat">对话模型</option>
                      <option value="realtime">实时语音模型</option>
                      <option value="asr">语音识别引擎</option>
                      <option value="tts">语音合成引擎</option>
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">接口协议</FieldLabel>
                    <select
                      aria-label="接口协议"
                      value={credProtocol}
                      onChange={(e) => {
                        const nextProto = e.target.value
                        setCredProtocol(nextProto)
                        if (nextProto === 'local_omni') {
                          setCredCategory('realtime')
                          if (credName === '主力对话模型') {
                            setCredName('本地原生全模态语音')
                          }
                        }
                      }}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    >
                      {WIZARD_PROTOCOLS.map((p) => (
                        <option key={p.value} value={p.value}>
                          {p.label}
                        </option>
                      ))}
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">通道显示名称</FieldLabel>
                    <input
                      aria-label="通道显示名称"
                      value={credName}
                      onChange={(e) => setCredName(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">模型标识名称</FieldLabel>
                    <input
                      aria-label="模型标识名称"
                      value={credModel}
                      onChange={(e) => setCredModel(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                </div>

                {credProtocol === 'local_omni' && (
                  <div className="space-y-3 rounded-lg border border-emerald-400/30 bg-emerald-500/10 p-3">
                    <div className="text-[11px] leading-relaxed text-emerald-100">
                      本地原生全模态语音直接接收音频流，无需部署或绑定独立语音识别通道即可判定语音链路就绪。
                    </div>
                    <div className="grid grid-cols-3 gap-2.5">
                      <Field className="flex flex-col gap-1">
                        <FieldLabel className="text-white/85">传输方式</FieldLabel>
                        <select
                          aria-label="传输方式"
                          value={omniTransport}
                          onChange={(e) => setOmniTransport(e.target.value as 'auto' | 'ws_realtime' | 'http_audio')}
                          className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                        >
                          <option value="auto">自动识别</option>
                          <option value="ws_realtime">实时双向流</option>
                          <option value="http_audio">音频分段直入</option>
                        </select>
                      </Field>
                      <Field className="flex flex-col gap-1">
                        <FieldLabel className="text-white/85">发声方式</FieldLabel>
                        <select
                          aria-label="发声方式"
                          value={omniVoiceOut}
                          onChange={(e) => setOmniVoiceOut(e.target.value as 'auto' | 'native_audio' | 'hybrid_tts')}
                          className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                        >
                          <option value="auto">自动联动</option>
                          <option value="native_audio">原生音频直出</option>
                          <option value="hybrid_tts">自定义音色联动</option>
                        </select>
                      </Field>
                      <Field className="flex flex-col gap-1">
                        <FieldLabel className="text-white/85">原生说话人</FieldLabel>
                        <input
                          aria-label="原生说话人"
                          value={omniVoice}
                          onChange={(e) => setOmniVoice(e.target.value)}
                          className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                        />
                      </Field>
                    </div>
                  </div>
                )}

                {credProtocol === 'openai_tts' && (
                  <div
                    role="note"
                    className="rounded-lg border border-amber-400/35 bg-amber-500/10 px-3 py-2 text-[11px] leading-relaxed text-amber-100"
                  >
                    商用许可提示：标准兼容语音服务可对接 IndexTTS-2.5、ZONOS3-Mini、voicebox 等节点，部署 IndexTTS-2.5 兼容节点前请核验商用营收阈值。
                  </div>
                )}

                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">服务访问地址</FieldLabel>
                  <input
                    aria-label="服务访问地址"
                    value={credBaseUrl}
                    onChange={(e) => setCredBaseUrl(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">访问密钥（内网免密服务可留空，保存后永不明文回显）</FieldLabel>
                  <input
                    aria-label="访问密钥"
                    type="password"
                    value={credSecret}
                    onChange={(e) => setCredSecret(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                {probeSummary && (
                  <div className="rounded-lg border border-emerald-400/30 bg-emerald-500/10 px-3 py-2 text-emerald-200">
                    {probeSummary}
                  </div>
                )}

                <div className="flex justify-end gap-2 pt-1">
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleTestProvider()}
                    className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-3 py-1.5 text-white/85 hover:bg-white/[0.1]"
                  >
                    当场首字测速
                  </button>
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleSaveProvider()}
                    className="rounded-lg bg-[#81ff07] px-3.5 py-1.5 font-medium text-black font-semibold hover:brightness-105"
                  >
                    加密保存并下一步
                  </button>
                </div>
              </div>
            </div>
          )}

          {step === 3 && (
            <div className="space-y-4">
              <div className="grid grid-cols-2 gap-3">
                {PACK_TEMPLATES.map((tpl) => {
                  const chosen = selectedPack === tpl.id
                  return (
                    <button
                      key={tpl.id}
                      type="button"
                      onClick={() => setSelectedPack(tpl.id)}
                      className={`rounded-xl border p-4 text-left transition ${
                        chosen
                          ? 'border-sky-400 bg-[#81ff07]/10 text-black font-semibold'
                          : 'border-white/[0.09] bg-[#0a0a0a]/50 text-[#c4c4c4] hover:bg-white/[0.04]'
                      }`}
                    >
                      <div className="font-semibold text-white">{tpl.name}</div>
                      <p className="mt-1.5 text-[11px] leading-relaxed text-[#c4c4c4]">{tpl.summary}</p>
                    </button>
                  )
                })}
              </div>

              <div className="space-y-3 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div>
                    <div className="font-semibold text-white">选择坐席声音</div>
                    <div className="text-[11px] text-[#9b9b9b]">
                      无需录制真人声音，直接试听并选用官方推荐预置音色，或用一句话定制专属坐席声音
                    </div>
                  </div>
                  <button
                    type="button"
                    onClick={() => setDesignOpen((prev) => !prev)}
                    className="rounded-lg border border-violet-400/40 bg-violet-500/15 px-3 py-1.5 text-[11px] font-medium text-violet-200 hover:bg-violet-500/25"
                  >
                    {designOpen ? '收起定制面板' : '一句话定制专属声音'}
                  </button>
                </div>

                {catalogLoading ? (
                  <div className="py-3 text-center text-[11px] text-[#9b9b9b]">正在加载推荐预置音色...</div>
                ) : (
                  <div className="grid grid-cols-3 gap-2.5">
                    {recommendedPresets.map((item) => {
                      const isPlaying = previewAudioKey === `preset:${item.catalog_key}`
                      const isLoading = previewAudioKey === `loading:preset:${item.catalog_key}`
                      const isAdopting = adoptingVoiceKey === item.catalog_key
                      const isSelected = Boolean(
                        selectedVoiceId && item.adopted_voice_id && selectedVoiceId === item.adopted_voice_id,
                      )
                      return (
                        <div
                          key={item.catalog_key}
                          className={`flex flex-col justify-between gap-2.5 rounded-xl border p-3 transition ${
                            isSelected
                              ? 'border-emerald-400/60 bg-emerald-500/15'
                              : 'border-white/[0.09] bg-white/[0.03]'
                          }`}
                        >
                          <div className="space-y-1">
                            <div className="flex items-center justify-between gap-1">
                              <span className="truncate font-medium text-white">
                                {displayVoiceName(item.name, item.speaker_ref)}
                              </span>
                              {isSelected && (
                                <span className="shrink-0 rounded-full bg-emerald-500/25 px-1.5 py-0.5 text-[10px] text-emerald-200">
                                  已选
                                </span>
                              )}
                            </div>
                            <div className="flex flex-wrap gap-1 text-[10px] text-[#c4c4c4]">
                              <span className="rounded bg-white/10 px-1.5 py-0.5">
                                {engineKindLabel(item.engine_kind)}
                              </span>
                              <span className="rounded bg-white/[0.06] px-1.5 py-0.5">
                                {genderLabel(item.gender)}
                              </span>
                            </div>
                          </div>
                          <div className="flex items-center justify-end gap-1.5">
                            <button
                              type="button"
                              disabled={isLoading}
                              onClick={() => void handlePreviewPreset(item)}
                              className="rounded-md border border-white/[0.16] bg-white/[0.06] px-2 py-1 text-[11px] text-white hover:bg-white/[0.12] disabled:opacity-50"
                            >
                              {isLoading ? '合成中...' : isPlaying ? '停止' : '试听'}
                            </button>
                            <button
                              type="button"
                              disabled={isAdopting}
                              onClick={() => void handleAdoptWizardPreset(item)}
                              className={`rounded-md px-2.5 py-1 text-[11px] font-medium text-white disabled:opacity-50 ${
                                isSelected ? 'bg-emerald-600 hover:bg-emerald-500' : 'bg-[#81ff07] hover:brightness-105'
                              }`}
                            >
                              {isAdopting ? '选用中...' : isSelected ? '已选用' : '选用'}
                            </button>
                          </div>
                        </div>
                      )
                    })}
                  </div>
                )}

                {designOpen && (
                  <div className="space-y-3 rounded-xl border border-violet-400/30 bg-violet-950/20 p-3.5">
                    <div className="font-medium text-violet-100">一句话定制专属声音</div>
                    <div className="grid grid-cols-2 gap-3">
                      <Field className="flex flex-col gap-1">
                        <FieldLabel className="text-[#c4c4c4]">音色设计引擎</FieldLabel>
                        <select
                          aria-label="音色设计引擎"
                          value={designEngine}
                          onChange={(e) => setDesignEngine(e.target.value)}
                          className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-violet-400"
                        >
                          {WIZARD_DESIGN_ENGINES.map((eng) => (
                            <option key={eng.value} value={eng.value}>
                              {eng.label}
                            </option>
                          ))}
                        </select>
                      </Field>
                      <Field className="flex flex-col gap-1">
                        <FieldLabel className="text-[#c4c4c4]">专属音色名称</FieldLabel>
                        <input
                          aria-label="专属音色名称"
                          value={designName}
                          onChange={(e) => setDesignName(e.target.value)}
                          className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-violet-400"
                        />
                      </Field>
                    </div>
                    {designEngine === 'openai_tts' && (
                      <div className="grid grid-cols-2 gap-3 rounded-lg border border-amber-400/30 bg-amber-500/10 p-2.5">
                        <Field className="flex flex-col gap-1">
                          <FieldLabel className="text-amber-100">情绪细腻度</FieldLabel>
                          <input
                            aria-label="情绪细腻度"
                            type="number"
                            min="0.10"
                            max="0.60"
                            step="0.02"
                            value={designEmoAlpha}
                            onChange={(e) => setDesignEmoAlpha(e.target.value)}
                            className="h-8 rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 font-mono text-white outline-none"
                          />
                        </Field>
                        <Field className="flex flex-col gap-1">
                          <FieldLabel className="text-amber-100">音质精细度</FieldLabel>
                          <input
                            aria-label="音质精细度"
                            type="number"
                            min="10"
                            max="40"
                            step="1"
                            value={designCfmSteps}
                            onChange={(e) => setDesignCfmSteps(e.target.value)}
                            className="h-8 rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 font-mono text-white outline-none"
                          />
                        </Field>
                      </div>
                    )}

                    {designEngine === 'local_ming' && (
                      <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-2 text-[11px] text-black font-semibold">
                        <span>
                          {designMingMode === 'freeform'
                            ? '导演自由表达模式已开启（与音色属性互斥）'
                            : '音色属性定制模式（不可与导演自由表达混用）'}
                        </span>
                        <div className="flex gap-1.5">
                          <button
                            type="button"
                            onClick={() => setDesignMingMode('attribute')}
                            className={`rounded px-2 py-0.5 ${
                              designMingMode === 'attribute' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/10 text-[#c4c4c4]'
                            }`}
                          >
                            音色属性
                          </button>
                          <button
                            type="button"
                            onClick={() => setDesignMingMode('freeform')}
                            className={`rounded px-2 py-0.5 ${
                              designMingMode === 'freeform' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/10 text-[#c4c4c4]'
                            }`}
                          >
                            导演自由表达
                          </button>
                        </div>
                      </div>
                    )}

                    <Field className="flex flex-col gap-1">
                      <FieldLabel className="text-[#c4c4c4]">音色风格描述（性别、年龄、口音、语速与情绪）</FieldLabel>
                      <input
                        aria-label="音色风格描述"
                        value={designPrompt}
                        onChange={(e) => setDesignPrompt(e.target.value)}
                        className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-violet-400"
                      />
                    </Field>
                    <Field className="flex flex-col gap-1">
                      <FieldLabel className="text-[#c4c4c4]">试听台词</FieldLabel>
                      <input
                        aria-label="试听台词"
                        value={designPreviewText}
                        onChange={(e) => setDesignPreviewText(e.target.value)}
                        className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-violet-400"
                      />
                    </Field>
                    <div className="flex justify-end">
                      <button
                        type="button"
                        disabled={designBusy}
                        onClick={() => void handleGenerateDesign()}
                        className="rounded-lg bg-violet-600 px-3.5 py-1.5 font-medium text-white hover:bg-violet-500 disabled:opacity-50"
                      >
                        {designBusy ? '正在生成候选...' : '生成 3 组候选试听'}
                      </button>
                    </div>

                    {designCandidates.length > 0 && (
                      <div className="grid grid-cols-3 gap-2">
                        {designCandidates.map((cand) => {
                          const playing = previewAudioKey === `design:${cand.index}`
                          const committing = committingIdx === cand.index
                          return (
                            <div
                              key={cand.index}
                              className="flex flex-col justify-between gap-2 rounded-lg border border-white/[0.09] bg-white/[0.04] p-2.5"
                            >
                              <div>
                                <div className="font-medium text-white">候选方案 {cand.index + 1}</div>
                                <div className="text-[10px] text-[#9b9b9b]">
                                  {typeof cand.duration_ms === 'number'
                                    ? `时长 ${(cand.duration_ms / 1000).toFixed(1)} 秒`
                                    : '带水印试听切片'}
                                  {typeof cand.snr_db === 'number' ? ` · 清晰度 ${cand.snr_db.toFixed(1)} dB` : ''}
                                </div>
                              </div>
                              <div className="flex items-center justify-end gap-1.5">
                                <button
                                  type="button"
                                  onClick={() => void handlePreviewDesignCandidate(cand)}
                                  className="rounded-md border border-white/[0.16] bg-white/[0.06] px-2 py-1 text-[11px] text-white hover:bg-white/[0.12]"
                                >
                                  {playing ? '停止' : '试听'}
                                </button>
                                <button
                                  type="button"
                                  disabled={committing}
                                  onClick={() => void handleCommitDesignCandidate(cand)}
                                  className="rounded-md bg-emerald-600 px-2 py-1 text-[11px] font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                                >
                                  {committing ? '保存中...' : '定稿选用'}
                                </button>
                              </div>
                            </div>
                          )
                        })}
                      </div>
                    )}
                  </div>
                )}

                {selectedVoiceId && (
                  <div className="rounded-lg border border-emerald-400/30 bg-emerald-500/10 px-3 py-2 text-[11px] text-emerald-200">
                    已选坐席声音：{selectedVoiceName || selectedVoiceId}（装配路由后，第 4 步回环试拨将立即使用该声音应答）
                  </div>
                )}
              </div>

              {packAppliedMsg && (
                <div className="rounded-xl border border-emerald-400/30 bg-emerald-500/10 p-3 text-emerald-200">
                  {packAppliedMsg}
                </div>
              )}

              <div className="flex justify-end gap-2">
                <button
                  type="button"
                  disabled={busy}
                  onClick={() => void handleApplyPack()}
                  className="rounded-lg bg-emerald-600 px-4 py-2 font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                >
                  {busy ? '正在装配模板...' : '一键灌装并生成路由'}
                </button>
              </div>
            </div>
          )}

          {step === 4 && (
            <div className="space-y-4">
              <div className="flex gap-2">
                <button
                  type="button"
                  onClick={() => setVerifyMode('loopback')}
                  className={`rounded-full px-3.5 py-1.5 font-medium ${
                    verifyMode === 'loopback' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.06] text-[#c4c4c4]'
                  }`}
                >
                  内网麦克风真机回环试拨（免外线）
                </button>
                <button
                  type="button"
                  onClick={() => setVerifyMode('dial')}
                  className={`rounded-full px-3.5 py-1.5 font-medium ${
                    verifyMode === 'dial' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.06] text-[#c4c4c4]'
                  }`}
                >
                  拨打外部手机号或内网分机
                </button>
              </div>

              {verifyMode === 'loopback' ? (
                <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-4">
                  <div className="flex items-center justify-between">
                    <div>
                      <div className="font-semibold text-white">免外线真机回环试拨</div>
                      <div className="text-[11px] text-[#9b9b9b]">
                        直连正式语音会话管线，支持首句问候、实时语音打断、录音封存与挂机后表单字段自动提取，且不计入正式业务指标。
                      </div>
                    </div>
                    <div className="flex gap-2">
                      {loopState === 'idle' || loopState === 'ended' ? (
                        <button
                          type="button"
                          onClick={() => void handleStartLoopback()}
                          className="rounded-lg bg-emerald-600 px-3.5 py-1.5 font-medium text-white hover:bg-emerald-500"
                        >
                          开始麦克风试拨
                        </button>
                      ) : (
                        <>
                          <button
                            type="button"
                            onClick={handleBargeIn}
                            className="rounded-lg border border-amber-400/40 bg-amber-500/15 px-3 py-1.5 text-amber-200 hover:bg-amber-500/25"
                          >
                            模拟说话打断
                          </button>
                          <button
                            type="button"
                            onClick={handleHangupLoopback}
                            className="rounded-lg bg-rose-600 px-3.5 py-1.5 font-medium text-white hover:bg-rose-500"
                          >
                            挂断并验收
                          </button>
                        </>
                      )}
                    </div>
                  </div>

                  <div className="max-h-48 space-y-1.5 overflow-y-auto rounded-lg border border-white/[0.09] bg-[#0a0a0a] p-3">
                    {loopLines.length === 0 ? (
                      <div className="text-[#9b9b9b]">
                        {loopState === 'connecting'
                          ? '正在建立加密语音回环通道...'
                          : loopState === 'live'
                            ? '回环试拨已接通，请直接对着麦克风说话...'
                            : '点击上方按钮发起免外线真机试拨，实时字幕与打断效果将在此展示。'}
                      </div>
                    ) : (
                      loopLines.map((line) => (
                        <div key={line.seq} className="flex gap-2">
                          <span className={line.role === 'assistant' ? 'text-[#81ff07]' : 'text-emerald-300'}>
                            {line.role === 'assistant' ? '智能应答：' : '本机测试：'}
                          </span>
                          <span className="text-white/85">{line.text}</span>
                        </div>
                      ))
                    )}
                  </div>

                  {(loopSealStatus || loopFields.length > 0) && (
                    <div className="space-y-2 rounded-lg border border-emerald-400/30 bg-emerald-500/10 p-3">
                      <div className="font-medium text-emerald-200">
                        验收回执：{loopSealStatus === 'verified' ? '双轨录音封存验真通过' : '已完成试拨录音封存'}
                      </div>
                      {loopFields.length > 0 && (
                        <div className="flex flex-wrap gap-2">
                          {loopFields.map((f) => (
                            <span
                              key={f.key}
                              className="rounded-full border border-emerald-300/30 bg-white/[0.04] px-2.5 py-1 text-[11px] text-emerald-100"
                            >
                              {f.label || f.key}：{f.value}
                            </span>
                          ))}
                        </div>
                      )}
                    </div>
                  )}
                </div>
              ) : (
                <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.04] p-4">
                  <div className="grid grid-cols-2 gap-3">
                    <Field className="flex flex-col gap-1">
                      <FieldLabel className="text-[#c4c4c4]">选择测试路由</FieldLabel>
                      <select
                        aria-label="选择测试路由"
                        value={dialRouteId}
                        onChange={(e) => setDialRouteId(e.target.value)}
                        className="h-9 rounded-lg border border-white/[0.09] bg-[#171717] px-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                      >
                        <option value="">自动匹配默认路由</option>
                        {routes.map((r) => (
                          <option key={r.id} value={r.id}>
                            {r.name}
                          </option>
                        ))}
                      </select>
                    </Field>
                    <Field className="flex flex-col gap-1">
                      <FieldLabel className="text-[#c4c4c4]">目标手机号或内网分机号</FieldLabel>
                      <input
                        aria-label="目标手机号或内网分机号"
                        value={dialNumber}
                        onChange={(e) => setDialNumber(e.target.value)}
                        className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                      />
                    </Field>
                  </div>
                  {dialResult && (
                    <div className="rounded-lg border border-emerald-400/30 bg-emerald-500/10 px-3 py-2 text-emerald-200">
                      {dialResult}
                    </div>
                  )}
                  <div className="flex justify-end">
                    <button
                      type="button"
                      disabled={busy}
                      onClick={() => void handleExternalDial()}
                      className="rounded-lg bg-[#81ff07] px-4 py-1.5 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                    >
                      发起外呼验收
                    </button>
                  </div>
                </div>
              )}
            </div>
          )}
        </div>

        <div className="flex items-center justify-between border-t border-white/[0.09] bg-[#0a0a0a]/50 px-6 py-3.5 text-xs">
          <button
            type="button"
            disabled={step === 1}
            onClick={() => setStep((prev) => (prev > 1 ? ((prev - 1) as 1 | 2 | 3 | 4) : 1))}
            className="rounded-lg border border-white/[0.16] px-3.5 py-1.5 text-[#c4c4c4] hover:bg-white/[0.08] disabled:opacity-40"
          >
            上一步
          </button>

          <div className="flex gap-2">
            {step < 4 ? (
              <button
                type="button"
                onClick={() => setStep((prev) => (prev < 4 ? ((prev + 1) as 1 | 2 | 3 | 4) : 4))}
                className="rounded-lg bg-[#81ff07] px-4 py-1.5 font-medium text-black font-semibold hover:brightness-105"
              >
                下一步
              </button>
            ) : (
              <button
                type="button"
                onClick={() => {
                  cleanupLoopback()
                  onCompleted()
                }}
                className="rounded-lg bg-emerald-600 px-4 py-1.5 font-medium text-white hover:bg-emerald-500"
              >
                完成开通并进入工作台
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  )
}
