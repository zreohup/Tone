import { Field, FieldLabel } from '@ui-sdk/react/field'
import { lazy, Suspense, useEffect, useRef, useState } from 'react'
import { CheckboxField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassCard } from '../../components/liquid-glass/glass-card'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { formatUserError } from '../../err/biz-err'
import { apiFetch, fetchBlobWithPoP } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { GuardItem, VoiceItem } from '../../lib/types'
import type { StudioVoiceItem, VoiceSourceKind } from './voice_studio'

const LazyVaultPanel = lazy(() => import('../../vault/vault-panel'))
const LazyVoiceStudio = lazy(() => import('./voice_studio'))

type RawVoiceRow = Partial<VoiceItem> & {
  source_kind?: string
  engine_kind?: string
  speaker_ref?: string
  gender?: string
  lang?: string
  tags?: string[]
  fallback_id?: string
  snr_db?: number
  wer_accuracy_pct?: number
  auth_doc_hash?: string
  enabled?: boolean
}

function normalizeVoiceRow(raw: RawVoiceRow): StudioVoiceItem {
  const rawSource = raw.source_kind
  const sourceKind: VoiceSourceKind =
    rawSource === 'preset' || rawSource === 'designed' || rawSource === 'cloned'
      ? rawSource
      : 'cloned'
  const status: StudioVoiceItem['status'] =
    raw.status === 'revoked' || raw.enabled === false
      ? 'revoked'
      : raw.status === 'sampling'
        ? 'sampling'
        : 'ready'
  return {
    id: String(raw.id ?? ''),
    name: String(raw.name ?? '未命名音色'),
    role: raw.role === 'verify_subject' ? 'verify_subject' : 'tts_clone',
    status,
    sourceKind,
    engineKind: String(raw.engine_kind ?? 'local_cosy'),
    speakerRef: String(raw.speaker_ref ?? ''),
    gender: String(raw.gender ?? 'female'),
    lang: String(raw.lang ?? 'zh-CN'),
    tags: Array.isArray(raw.tags) ? raw.tags.map(String) : [],
    fallbackId: raw.fallback_id ? String(raw.fallback_id) : undefined,
    snrDb: Number(raw.snrDb ?? raw.snr_db ?? 25),
    werAccuracyPct: Number(raw.werAccuracyPct ?? raw.wer_accuracy_pct ?? 95),
    authDocHash: String(raw.authDocHash ?? raw.auth_doc_hash ?? ''),
    watermarkTag: String(raw.watermarkTag ?? '声纹保护水印'),
  }
}

function voiceSourceBadge(kind: VoiceSourceKind): { label: string; cls: string } {
  if (kind === 'preset') {
    return { label: '预置', cls: 'bg-emerald-500/20 text-emerald-300 border-emerald-400/30' }
  }
  if (kind === 'designed') {
    return { label: '一句话定制', cls: 'bg-[#81ff07]/10 text-[#81ff07] border-[#81ff07]/40' }
  }
  return { label: '真人克隆', cls: 'bg-violet-500/20 text-violet-300 border-violet-400/30' }
}

function voiceEngineText(engineKind: string): string {
  switch (engineKind) {
    case 'local_omni':
      return '本地原生全模态语音'
    case 'local_voxcpm':
      return 'VoxCPM2 本地高保真语音'
    case 'local_ming':
      return '蚂蚁百灵本地轻量语音'
    case 'local_qwen3':
      return '本地千问语音'
    case 'local_moss':
      return '本地开源语音'
    case 'local_cosy':
      return '本地级联合成'
    case 'openai_tts':
      return '标准兼容语音服务'
    case 'minimax_cloud':
      return 'MiniMax 云端语音'
    case 'bailian_cloud':
      return '百炼云端语音'
    case 'doubao_cloud':
      return '豆包云端语音'
    case 'moss_cloud':
      return 'MOSS 实时语音'
    default:
      return '本地合成'
  }
}

function downsampleToInt16(chunks: Float32Array[], inRate: number, targetRate: number): Int16Array {
  let total = 0
  for (const c of chunks) total += c.length
  const merged = new Float32Array(total)
  let offset = 0
  for (const c of chunks) {
    merged.set(c, offset)
    offset += c.length
  }
  const ratio = Math.max(1, inRate / targetRate)
  const outLen = Math.floor(merged.length / ratio)
  const out = new Int16Array(outLen)
  for (let i = 0; i < outLen; i += 1) {
    const start = Math.floor(i * ratio)
    const end = Math.min(merged.length, Math.floor((i + 1) * ratio))
    let sum = 0
    const count = Math.max(1, end - start)
    for (let j = start; j < end; j += 1) sum += merged[j]
    const sample = Math.max(-1, Math.min(1, sum / count))
    out[i] = sample < 0 ? sample * 0x8000 : sample * 0x7fff
  }
  return out
}

function int16ToBase64(pcm: Int16Array): string {
  const bytes = new Uint8Array(pcm.buffer, pcm.byteOffset, pcm.byteLength)
  let bin = ''
  const step = 0x8000
  for (let i = 0; i < bytes.length; i += step) {
    bin += String.fromCharCode(...bytes.subarray(i, i + step))
  }
  return btoa(bin)
}

function computeSnrDb(chunks: Float32Array[]): number {
  if (chunks.length === 0) return 0
  const frameEnergies: number[] = []
  for (const c of chunks) {
    let sumSq = 0
    for (let i = 0; i < c.length; i += 1) sumSq += c[i] * c[i]
    frameEnergies.push(sumSq / Math.max(1, c.length))
  }
  frameEnergies.sort((a, b) => a - b)
  const noiseFloor = Math.max(1e-7, frameEnergies[Math.floor(frameEnergies.length * 0.15)] ?? 1e-7)
  const signalPower = Math.max(noiseFloor, frameEnergies[Math.floor(frameEnergies.length * 0.85)] ?? noiseFloor)
  return Math.round(10 * Math.log10(signalPower / noiseFloor) * 10) / 10
}

function guardActionLabel(action: string): string {
  if (action === 'flush_transfer') return '即时转人工'
  if (action === 'alert_only') return '仅记录告警'
  return action
}

type OmniTransport = 'auto' | 'ws_realtime' | 'http_audio'
type OmniVoiceOut = 'auto' | 'native_audio' | 'hybrid_tts'

interface OmniScanHit {
  category: string
  protocol: string
  name: string
  base_url: string
  models?: string[]
  transport?: string
  latency_ms?: number
}

interface CredSummaryRow {
  id?: string
  category?: string
  protocol?: string
  name?: string
  base_url?: string
  model_name?: string
  extra_cfg?: Record<string, unknown>
}

function omniTransportLabel(val?: string): string {
  if (val === 'ws_realtime') return '实时双向流'
  if (val === 'http_audio') return '音频分段直入'
  return '自动识别'
}

function omniVoiceOutLabel(val?: string): string {
  if (val === 'native_audio') return '原生音频直出'
  if (val === 'hybrid_tts') return '自定义音色联动'
  return '自动联动'
}

export function SpeechPage() {
  const { openModal, notify } = useAppStore()
  const [voices, setVoices] = useState<StudioVoiceItem[]>([])
  const [guards, setGuards] = useState<GuardItem[]>([])
  const [challengePhrase, setChallengePhrase] = useState('点击开始后自动获取动态口令')
  const [isRecording10s, setIsRecording10s] = useState(false)
  const [liveSnrDb, setLiveSnrDb] = useState(0)
  const [levelBars, setLevelBars] = useState<number[]>(Array.from({ length: 12 }, () => 18))
  const [authorized, setAuthorized] = useState(false)
  const [previewingId, setPreviewingId] = useState('')
  const [query, setQuery] = useState('')
  const [newKeyword, setNewKeyword] = useState('')
  const [sandboxText, setSandboxText] = useState('')
  const [sandboxResult, setSandboxResult] = useState('输入测试语句后点击测试规则匹配')
  const [loadError, setLoadError] = useState('')
  const [cfgId, setCfgId] = useState('')
  const [cfgName, setCfgName] = useState('默认语音人设')
  const [cfgVoiceId, setCfgVoiceId] = useState('')
  const [cfgPrompt, setCfgPrompt] = useState('')
  const [cfgGreeting, setCfgGreeting] = useState('')
  const [cfgObjective, setCfgObjective] = useState('')
  const [cfgSoothing, setCfgSoothing] = useState('')
  const [strictCascade, setStrictCascade] = useState(false)
  const [showVault, setShowVault] = useState(false)
  const [omniName, setOmniName] = useState('本地原生全模态语音')
  const [omniBaseUrl, setOmniBaseUrl] = useState('')
  const [omniModel, setOmniModel] = useState('')
  const [omniSecret, setOmniSecret] = useState('')
  const [omniTransport, setOmniTransport] = useState<OmniTransport>('auto')
  const [omniVoiceOut, setOmniVoiceOut] = useState<OmniVoiceOut>('auto')
  const [omniVoice, setOmniVoice] = useState('Chelsie')
  const [omniScanning, setOmniScanning] = useState(false)
  const [omniProbing, setOmniProbing] = useState(false)
  const [omniSaving, setOmniSaving] = useState(false)
  const [omniHits, setOmniHits] = useState<OmniScanHit[]>([])
  const [omniProbeMsg, setOmniProbeMsg] = useState('')
  const [omniProbeOk, setOmniProbeOk] = useState<boolean | null>(null)

  const mediaStreamRef = useRef<MediaStream | null>(null)
  const audioCtxRef = useRef<AudioContext | null>(null)
  const processorRef = useRef<ScriptProcessorNode | null>(null)
  const pcmChunksRef = useRef<Float32Array[]>([])
  const sampleRateRef = useRef<number>(16000)
  const stopTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const capturedPcmRef = useRef<Int16Array | null>(null)
  const previewAudioRef = useRef<HTMLAudioElement | null>(null)

  const refreshVoices = async () => {
    try {
      const vRes = await apiFetch<{ items?: RawVoiceRow[]; voices?: RawVoiceRow[] }>(
        'GET',
        '/api/v1/voices',
        undefined,
        true,
      )
      const list = (vRes.voices ?? vRes.items ?? []).map(normalizeVoiceRow)
      setVoices(list)
    } catch {
      // keep existing voices state on background refresh error
    }
  }

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoadError('')
      try {
        const [vRes, gRes, cRes, credRes] = await Promise.allSettled([
          apiFetch<{ items?: RawVoiceRow[]; voices?: RawVoiceRow[] }>('GET', '/api/v1/voices', undefined, true),
          apiFetch<{ items?: GuardItem[]; guards?: GuardItem[] }>('GET', '/api/v1/guards', undefined, true),
          apiFetch<{
            configs?: Array<{
              id?: string
              name?: string
              voice_id?: string
              system_prompt?: string
              greeting?: string
              objective?: string
              soothing_text?: string
              strict_cascade?: boolean
            }>
          }>('GET', '/api/v1/speech-configs', undefined, true),
          apiFetch<{ items?: CredSummaryRow[]; creds?: CredSummaryRow[] }>('GET', '/api/v1/creds', undefined, true),
        ])
        if (cancelled) return
        if (vRes.status === 'fulfilled') {
          setVoices((vRes.value.voices ?? vRes.value.items ?? []).map(normalizeVoiceRow))
        } else {
          setLoadError(formatUserError(vRes.reason, '音色列表加载失败，请稍后重试'))
        }
        if (gRes.status === 'fulfilled') {
          setGuards(gRes.value.guards ?? gRes.value.items ?? [])
        }
        if (cRes.status === 'fulfilled' && Array.isArray(cRes.value.configs) && cRes.value.configs.length > 0) {
          const first = cRes.value.configs[0]
          setCfgId(first.id ?? '')
          setCfgName(first.name || '默认语音人设')
          setCfgVoiceId(first.voice_id ?? '')
          setCfgPrompt(first.system_prompt ?? '')
          setCfgGreeting(first.greeting ?? '')
          setCfgObjective(first.objective ?? '')
          setCfgSoothing(first.soothing_text ?? '')
          setStrictCascade(Boolean(first.strict_cascade))
        }
        if (credRes.status === 'fulfilled') {
          const creds = credRes.value.items ?? credRes.value.creds ?? []
          const existingOmni = creds.find((c) => c.protocol === 'local_omni')
          if (existingOmni) {
            if (existingOmni.name) setOmniName(existingOmni.name)
            if (existingOmni.base_url) setOmniBaseUrl(existingOmni.base_url)
            if (existingOmni.model_name) setOmniModel(existingOmni.model_name)
            const extra = existingOmni.extra_cfg
            if (extra && typeof extra === 'object') {
              const tr = String(extra.transport ?? 'auto')
              if (tr === 'ws_realtime' || tr === 'http_audio' || tr === 'auto') {
                setOmniTransport(tr)
              }
              const vo = String(extra.voice_out ?? 'auto')
              if (vo === 'native_audio' || vo === 'hybrid_tts' || vo === 'auto') {
                setOmniVoiceOut(vo)
              }
              if (typeof extra.omni_voice === 'string' && extra.omni_voice.trim()) {
                setOmniVoice(extra.omni_voice.trim())
              }
            }
          }
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(formatUserError(err, '加载语音与规则配置失败，请稍后重试'))
        }
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const stopMicCapture = () => {
    if (stopTimerRef.current) {
      clearTimeout(stopTimerRef.current)
      stopTimerRef.current = null
    }
    if (processorRef.current) {
      try {
        processorRef.current.disconnect()
      } catch {
        // ignore
      }
      processorRef.current = null
    }
    if (mediaStreamRef.current) {
      for (const track of mediaStreamRef.current.getTracks()) track.stop()
      mediaStreamRef.current = null
    }
    if (audioCtxRef.current && typeof audioCtxRef.current.close === 'function') {
      void audioCtxRef.current.close().catch(() => {})
      audioCtxRef.current = null
    }
  }

  useEffect(() => {
    return () => {
      stopMicCapture()
      if (previewAudioRef.current) {
        previewAudioRef.current.pause()
        previewAudioRef.current = null
      }
    }
  }, [])

  const previewVoiceWav = async (voiceId: string, voiceName?: string) => {
    if (!voiceId) {
      notify('暂无可试听音色', '请先完成活体声纹建档或选择已启用音色', 'info')
      return
    }
    setPreviewingId(voiceId)
    try {
      if (previewAudioRef.current) {
        previewAudioRef.current.pause()
        previewAudioRef.current = null
      }
      const { blob } = await fetchBlobWithPoP(
        'POST',
        `/api/v1/voices/${encodeURIComponent(voiceId)}/preview`,
        { text: '您好，这是带声纹水印保护的机构标准语音试听测试。' },
      )
      const objectUrl = URL.createObjectURL(blob)
      const audio = new Audio(objectUrl)
      previewAudioRef.current = audio
      audio.onended = () => {
        URL.revokeObjectURL(objectUrl)
        setPreviewingId((prev) => (prev === voiceId ? '' : prev))
      }
      audio.onerror = () => {
        URL.revokeObjectURL(objectUrl)
        setPreviewingId((prev) => (prev === voiceId ? '' : prev))
      }
      await audio.play()
      notify('正在播放带水印试听音频', voiceName ? `当前音色：${voiceName}` : '语音合成试听已开始', 'info')
    } catch (err) {
      setPreviewingId('')
      notify('音色试听失败', formatUserError(err, '无法合成或播放该音色的试听音频'), 'error')
    }
  }

  const revokeVoice = (v: StudioVoiceItem) => {
    openModal({
      kind: 'confirm_slide',
      title: `撤权并停用音色 ${v.name}`,
      description: '撤权后该音色将立即停用且无法再用于外呼或呼入合成；若仍被活跃路由绑定，请先切换路由音色。',
      confirmLabel: '向右滑动确认撤权',
      danger: true,
      onConfirm: async () => {
        try {
          await apiFetch('POST', `/api/v1/voices/${encodeURIComponent(v.id)}/revoke`, {}, true)
          setVoices((prev) => prev.map((x) => (x.id === v.id ? { ...x, status: 'revoked' } : x)))
          if (cfgVoiceId === v.id) setCfgVoiceId('')
          notify('音色已撤权停用', `${v.name} 已从可用音色列表中下线`, 'success')
        } catch (err) {
          notify('音色撤权失败', formatUserError(err, '该音色可能仍被活跃路由绑定，请先解除路由引用'), 'error')
          throw err
        }
      },
    })
  }

  const finishAndUploadEnrollment = async (phrase: string) => {
    stopMicCapture()
    setIsRecording10s(false)
    const chunks = pcmChunksRef.current
    const inRate = sampleRateRef.current
    const targetRate = 16000
    const pcm16 = downsampleToInt16(chunks, inRate, targetRate)
    capturedPcmRef.current = pcm16
    const snrDb = computeSnrDb(chunks)
    setLiveSnrDb(snrDb)

    if (!authorized) {
      notify('请先勾选书面授权声明', '克隆音色必须绑定书面授权确认', 'error')
      return
    }
    if (pcm16.length === 0) {
      notify('未采集到有效麦克风音频', '请确认已授予麦克风权限并清晰朗读口令', 'error')
      return
    }

    try {
      const pcmB64 = int16ToBase64(pcm16)
      const res = await apiFetch<{ id?: string; snr_db?: number; wer_accuracy_pct?: number }>(
        'POST',
        '/api/v1/voices/enroll',
        {
          name: '新注册活体音色',
          phrase,
          role: 'tts_clone',
          sample_rate: targetRate,
          pcm_b64: pcmB64,
          snr_db: snrDb,
          enabled: true,
        },
        true,
      )
      setVoices((prev) => [
        {
          id: res.id || `vc_${Date.now()}`,
          name: '新注册活体音色',
          role: 'tts_clone',
          status: 'ready',
          sourceKind: 'cloned',
          engineKind: 'local_cosy',
          speakerRef: res.id || '',
          gender: 'female',
          lang: 'zh-CN',
          tags: ['真人克隆'],
          snrDb: res.snr_db ?? snrDb,
          werAccuracyPct: res.wer_accuracy_pct ?? 95,
          authDocHash: 'verified',
          watermarkTag: '声纹保护水印',
        },
        ...prev,
      ])
      notify('活体声纹建档完成', `已上传 ${Math.round(pcm16.length / targetRate)} 秒采样并通过核验`, 'success')
    } catch (err) {
      notify('活体建档失败', formatUserError(err, '声纹核验未通过，请在安静环境下重新朗读口令'), 'error')
    }
  }

  const toggleSample = async () => {
    if (isRecording10s) {
      await finishAndUploadEnrollment(challengePhrase)
      return
    }

    let nextPhrase = '青松映照晨雾驿站七号灯塔'
    try {
      const chRes = await apiFetch<{ challenge?: string; phrase?: string }>(
        'POST',
        '/api/v1/voices/challenge',
        {},
        true,
      )
      const resolved = chRes.challenge ?? chRes.phrase ?? ''
      if (resolved) nextPhrase = resolved
    } catch {
      // keep fallback phrase if challenge endpoint is unavailable
    }
    setChallengePhrase(nextPhrase)

    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
      notify('麦克风不可用', '当前运行环境不支持麦克风采样，请确认使用 HTTPS 安全连接', 'error')
      return
    }

    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        audio: {
          sampleRate: 16000,
          channelCount: 1,
          echoCancellation: true,
          noiseSuppression: true,
        },
        video: false,
      })
      const AudioCtx =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
      if (!AudioCtx) {
        for (const t of stream.getTracks()) t.stop()
        notify('音频引擎不可用', '当前浏览器无法初始化音频采样环境', 'error')
        return
      }
      const ctx = new AudioCtx({ sampleRate: 16000 })
      const source = ctx.createMediaStreamSource(stream)
      const analyser = ctx.createAnalyser()
      analyser.fftSize = 64
      const processor = ctx.createScriptProcessor(4096, 1, 1)

      pcmChunksRef.current = []
      sampleRateRef.current = ctx.sampleRate || 16000
      mediaStreamRef.current = stream
      audioCtxRef.current = ctx
      processorRef.current = processor

      const freqData = new Uint8Array(analyser.frequencyBinCount)
      processor.onaudioprocess = (ev) => {
        const input = ev.inputBuffer.getChannelData(0)
        pcmChunksRef.current.push(new Float32Array(input))
        analyser.getByteFrequencyData(freqData)
        const bars: number[] = []
        for (let i = 0; i < 12; i += 1) {
          const val = freqData[i] ?? 0
          bars.push(Math.max(14, Math.min(96, Math.round((val / 255) * 100))))
        }
        setLevelBars(bars)
        setLiveSnrDb(computeSnrDb(pcmChunksRef.current.slice(-12)))
      }

      source.connect(analyser)
      analyser.connect(processor)
      processor.connect(ctx.destination)

      setIsRecording10s(true)
      notify('10 秒活体采样已开始', '请清晰朗读随机动态口令', 'info')

      stopTimerRef.current = setTimeout(() => {
        void finishAndUploadEnrollment(nextPhrase)
      }, 10_000)
    } catch (err) {
      notify('麦克风采样启动失败', formatUserError(err, '请检查系统与浏览器麦克风授权设置'), 'error')
    }
  }

  const replayCapturedPcm = () => {
    const pcm = capturedPcmRef.current
    if (!pcm || pcm.length === 0) {
      notify('暂无已采集音频', '请先完成 10 秒活体采样', 'info')
      return
    }
    const AudioCtx =
      window.AudioContext ||
      (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext
    if (!AudioCtx) return
    const ctx = new AudioCtx({ sampleRate: 16000 })
    const buf = ctx.createBuffer(1, pcm.length, 16000)
    const ch = buf.getChannelData(0)
    for (let i = 0; i < pcm.length; i += 1) ch[i] = pcm[i] / 32768
    const src = ctx.createBufferSource()
    src.buffer = buf
    src.connect(ctx.destination)
    src.onended = () => void ctx.close().catch(() => {})
    src.start()
    notify('原声复听', '正在回放刚才录制的采样音频', 'info')
  }

  const testSandbox = async () => {
    if (!sandboxText.trim()) return
    try {
      const res = await apiFetch<{ matched_codes: string[] }>(
        'POST',
        '/api/v1/guards/test',
        { text: sandboxText },
        true,
      )
      const codes = res.matched_codes ?? []
      setSandboxResult(
        codes.length > 0
          ? `命中规则 ${codes.join('、')}（将触发实时转人工）`
          : '安全放行（否定前缀豁免或未命中敏感词条）',
      )
    } catch (err) {
      notify('规则测试失败', formatUserError(err, '敏感词沙盒校验失败，请稍后重试'), 'error')
    }
  }

  const publishGuards = async () => {
    try {
      if (newKeyword.trim()) {
        const kw = newKeyword.trim()
        const code = `G-CUST-${guards.length + 1}`
        await apiFetch(
          'POST',
          '/api/v1/guards',
          {
            code,
            phrases: [kw],
            action: 'flush_transfer',
            aliases: [],
            enabled: true,
          },
          true,
        )
        const item: GuardItem = {
          id: `grd_${Date.now()}`,
          code,
          keyword: kw,
          aliases: [],
          action: 'flush_transfer',
          negationGuard: true,
          collisionRisk: 0.01,
          enabled: true,
        }
        setGuards((prev) => [item, ...prev])
        setNewKeyword('')
      }
      notify('敏感词规则热更新成功', '匹配引擎已实时生效', 'success')
    } catch (err) {
      notify('规则发布失败', formatUserError(err, '敏感词规则保存失败，请稍后重试'), 'error')
    }
  }

  const scanLocalOmni = async () => {
    setOmniScanning(true)
    setOmniProbeMsg('')
    try {
      const res = await apiFetch<{ endpoints?: OmniScanHit[]; items?: OmniScanHit[] }>(
        'POST',
        '/api/v1/providers/scan',
        {},
        true,
      )
      const all = res.endpoints ?? res.items ?? []
      const hits = all.filter((ep) => ep.protocol === 'local_omni' || ep.category === 'realtime')
      setOmniHits(hits)
      if (hits.length === 0) {
        notify('内网扫描完成', '暂未发现本地原生全模态语音服务，可手动填写服务地址', 'info')
      } else {
        const first = hits[0]
        if (!omniBaseUrl.trim() && first.base_url) {
          setOmniBaseUrl(first.base_url)
          if (first.name) setOmniName(first.name)
          if (first.models?.[0]) setOmniModel(first.models[0])
          if (first.transport === 'ws_realtime' || first.transport === 'http_audio') {
            setOmniTransport(first.transport)
          }
        }
        notify('发现本地原生全模态语音', `已发现 ${hits.length} 个内网全模态语音端点`, 'success')
      }
    } catch (err) {
      notify('内网扫描失败', formatUserError(err, '扫描内网全模态算力服务失败，请稍后重试'), 'error')
    } finally {
      setOmniScanning(false)
    }
  }

  const probeLocalOmni = async () => {
    if (!omniBaseUrl.trim()) {
      notify('请填写服务访问地址', '填写本地原生全模态语音服务地址后再发起探活', 'error')
      return
    }
    setOmniProbing(true)
    setOmniProbeMsg('')
    setOmniProbeOk(null)
    try {
      const res = await apiFetch<{ ok?: boolean; latency_ms?: number; first_token_ms?: number; detail?: string }>(
        'POST',
        '/api/v1/providers/test',
        {
          category: 'realtime',
          protocol: 'local_omni',
          base_url: omniBaseUrl.trim(),
          model_name: omniModel.trim(),
          auth_scheme: omniSecret.trim() ? 'bearer' : 'none',
          secret: omniSecret.trim() || undefined,
          extra_cfg: {
            transport: omniTransport,
            voice_out: omniVoiceOut,
            omni_voice: omniVoice.trim() || 'Chelsie',
          },
        },
        true,
      )
      const ms = res.latency_ms ?? res.first_token_ms ?? 0
      if (res.ok) {
        setOmniProbeOk(true)
        setOmniProbeMsg(`探活通过 · ${omniTransportLabel(omniTransport)} · ${omniVoiceOutLabel(omniVoiceOut)} · 响应 ${ms} 毫秒`)
        notify('全模态语音探活通过', `响应延迟 ${ms} 毫秒，无需独立语音识别通道`, 'success')
      } else {
        setOmniProbeOk(false)
        setOmniProbeMsg('探活未通过，请核对服务地址、端口及模型名称')
        notify('全模态语音探活未通过', '请核对内网服务地址与端口状态', 'error')
      }
    } catch (err) {
      setOmniProbeOk(false)
      setOmniProbeMsg(formatUserError(err, '探活请求失败，请确认服务已启动'))
      notify('探活失败', formatUserError(err, '无法连通本地原生全模态语音服务'), 'error')
    } finally {
      setOmniProbing(false)
    }
  }

  const saveLocalOmni = async (overrideHit?: OmniScanHit) => {
    const targetUrl = (overrideHit?.base_url ?? omniBaseUrl).trim()
    if (!targetUrl) {
      notify('请填写服务访问地址', '保存本地原生全模态语音配置前需填写内网地址', 'error')
      return
    }
    const resolvedTransport: OmniTransport =
      overrideHit?.transport === 'ws_realtime' || overrideHit?.transport === 'http_audio'
        ? overrideHit.transport
        : omniTransport
    const resolvedName = (overrideHit?.name ?? omniName).trim() || '本地原生全模态语音'
    const resolvedModel = (overrideHit?.models?.[0] ?? omniModel).trim()
    setOmniSaving(true)
    try {
      await apiFetch(
        'POST',
        '/api/v1/creds',
        {
          category: 'realtime',
          protocol: 'local_omni',
          name: resolvedName,
          base_url: targetUrl,
          model_name: resolvedModel,
          auth_scheme: omniSecret.trim() ? 'bearer' : 'none',
          secret: omniSecret.trim() || undefined,
          extra_cfg: {
            transport: resolvedTransport,
            voice_out: omniVoiceOut,
            omni_voice: omniVoice.trim() || 'Chelsie',
          },
          is_default: true,
          enabled: true,
        },
        true,
      )
      if (overrideHit) {
        setOmniName(resolvedName)
        setOmniBaseUrl(targetUrl)
        setOmniModel(resolvedModel)
        setOmniTransport(resolvedTransport)
      }
      setOmniSecret('')
      notify('本地原生全模态语音已启用', '免独立语音识别链路已加密保存并设为默认引擎', 'success')
    } catch (err) {
      notify('保存全模态语音失败', formatUserError(err, '凭据保存未通过，请检查地址与参数后重试'), 'error')
    } finally {
      setOmniSaving(false)
    }
  }

  const saveSpeechConfig = async () => {
    try {
      const saved = await apiFetch<{ id?: string }>(
        'POST',
        '/api/v1/speech-configs',
        {
          id: cfgId || undefined,
          name: cfgName.trim() || '默认语音人设',
          voice_id: cfgVoiceId.trim(),
          system_prompt: cfgPrompt.trim(),
          greeting: cfgGreeting.trim(),
          objective: cfgObjective.trim(),
          soothing_text: cfgSoothing.trim(),
          strict_cascade: strictCascade,
          is_default: true,
        },
        true,
      )
      if (saved.id) setCfgId(saved.id)
      notify('语音人设与开场白已保存', '新通话接通后将自动生效', 'success')
    } catch (err) {
      notify('保存人设配置失败', formatUserError(err, '人设配置保存未通过，请检查字段后重试'), 'error')
    }
  }

  const activeVoices = voices.filter((v) => v.status !== 'revoked')
  const selectedDefaultVoice = activeVoices.find((v) => v.id === cfgVoiceId)
  const visibleGuards = guards.filter((g) => !query || g.keyword.includes(query) || g.code.includes(query))

  return (
    <div data-testid="page-p4-3" className="grid grid-cols-12 gap-4">
      <div className="col-span-12 flex items-center justify-between">
        <div className="text-xs text-[#9b9b9b]">
          统一管理三模态音色工坊、默认坐席人设、活体声纹建档、敏感词转接规则以及本机构模型与语音加密凭据
        </div>
        <button
          type="button"
          onClick={() => setShowVault((v) => !v)}
          className="rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-3.5 py-1.5 text-xs font-medium text-[#c4c4c4] hover:brightness-105/25"
        >
          {showVault ? '收起模型与语音凭据金库' : '展开模型与语音凭据金库'}
        </button>
      </div>

      {showVault && (
        <div className="col-span-12">
          <Suspense
            fallback={
              <div className="rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs text-[#9b9b9b]">
                正在加载机构凭据金库...
              </div>
            }
          >
            <LazyVaultPanel initialTab="creds" />
          </Suspense>
        </div>
      )}

      <section
        data-testid="local-omni-panel"
        className="col-span-12 space-y-3 rounded-2xl border border-emerald-400/20 bg-[#171717] p-4 text-xs"
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <div className="flex items-center gap-2">
              <h2 className="text-sm font-semibold text-white">本地原生全模态语音</h2>
              <span className="rounded-full border border-emerald-400/35 bg-emerald-500/15 px-2 py-0.5 text-[10px] font-medium text-emerald-200">
                免独立语音识别直入
              </span>
            </div>
            <p className="mt-0.5 text-[11px] text-[#9b9b9b]">
              直连内网原生全模态音频模型，无需部署独立语音识别服务；支持原生音频直出或联动本机构自定义音色
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={omniScanning}
              onClick={() => void scanLocalOmni()}
              className="h-9 rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-3.5 text-xs font-medium text-[#c4c4c4] hover:brightness-105/25 disabled:opacity-50"
            >
              {omniScanning ? '扫描内网中...' : '一键扫描内网全模态'}
            </button>
            <button
              type="button"
              disabled={omniProbing}
              onClick={() => void probeLocalOmni()}
              className="h-9 rounded-full border border-white/[0.16] bg-white/[0.06] px-3.5 text-xs font-medium text-white hover:bg-white/[0.12] disabled:opacity-50"
            >
              {omniProbing ? '探活中...' : '连通探活'}
            </button>
            <button
              type="button"
              disabled={omniSaving}
              onClick={() => void saveLocalOmni()}
              className="h-9 rounded-full bg-emerald-600 px-4 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
            >
              {omniSaving ? '保存中...' : '保存全模态引擎'}
            </button>
          </div>
        </div>

        {omniHits.length > 0 && (
          <div className="space-y-1.5 rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
            <div className="text-[11px] font-medium text-[#c4c4c4]">已发现的内网原生全模态服务端点</div>
            {omniHits.map((ep) => (
              <div
                key={`${ep.base_url}-${ep.name}`}
                className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-white/[0.09] bg-white/[0.03] px-3 py-2"
              >
                <div className="min-w-0">
                  <div className="flex flex-wrap items-center gap-1.5 font-medium text-white">
                    <span>{ep.name || '本地原生全模态语音'}</span>
                    <span className="rounded border border-[#81ff07]/40 bg-[#81ff07]/10 px-1.5 py-0.5 text-[10px] text-[#c4c4c4]">
                      {omniTransportLabel(ep.transport)}
                    </span>
                  </div>
                  <div className="font-mono text-[11px] text-[#9b9b9b]">
                    {ep.base_url}
                    {ep.models?.[0] ? ` · ${ep.models[0]}` : ''}
                    {typeof ep.latency_ms === 'number' ? ` · ${ep.latency_ms} 毫秒` : ''}
                  </div>
                </div>
                <div className="flex items-center gap-1.5">
                  <button
                    type="button"
                    onClick={() => {
                      setOmniName(ep.name || '本地原生全模态语音')
                      setOmniBaseUrl(ep.base_url)
                      setOmniModel(ep.models?.[0] ?? '')
                      if (ep.transport === 'ws_realtime' || ep.transport === 'http_audio') {
                        setOmniTransport(ep.transport)
                      }
                    }}
                    className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.1]"
                  >
                    填入表单
                  </button>
                  <button
                    type="button"
                    disabled={omniSaving}
                    onClick={() => void saveLocalOmni(ep)}
                    className="rounded-lg bg-emerald-600 px-2.5 py-1 text-[11px] font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                  >
                    一键启用
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}

        <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">通道显示名称</FieldLabel>
            <input
              aria-label="通道显示名称"
              value={omniName}
              onChange={(e) => setOmniName(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">服务访问地址</FieldLabel>
            <input
              aria-label="全模态服务访问地址"
              value={omniBaseUrl}
              onChange={(e) => setOmniBaseUrl(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">模型标识名称</FieldLabel>
            <input
              aria-label="全模态模型标识名称"
              value={omniModel}
              onChange={(e) => setOmniModel(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">传输方式</FieldLabel>
            <select
              aria-label="传输方式"
              value={omniTransport}
              onChange={(e) => setOmniTransport(e.target.value as OmniTransport)}
              className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            >
              <option value="auto">自动识别</option>
              <option value="ws_realtime">实时双向流</option>
              <option value="http_audio">音频分段直入</option>
            </select>
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">发声方式</FieldLabel>
            <select
              aria-label="发声方式"
              value={omniVoiceOut}
              onChange={(e) => setOmniVoiceOut(e.target.value as OmniVoiceOut)}
              className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            >
              <option value="auto">自动联动</option>
              <option value="native_audio">原生音频直出</option>
              <option value="hybrid_tts">自定义音色联动</option>
            </select>
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">原生说话人</FieldLabel>
            <input
              aria-label="原生说话人"
              value={omniVoice}
              onChange={(e) => setOmniVoice(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
        </div>

        <Field className="flex flex-col gap-1">
          <FieldLabel className="text-[#c4c4c4]">内网访问密钥（免密部署可留空，保存后不回显明文）</FieldLabel>
          <input
            aria-label="全模态内网访问密钥"
            type="password"
            value={omniSecret}
            onChange={(e) => setOmniSecret(e.target.value)}
            className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
          />
        </Field>

        {omniProbeMsg && (
          <div
            role="status"
            className={`rounded-xl border px-3 py-2 text-xs ${
              omniProbeOk
                ? 'border-emerald-400/35 bg-emerald-500/10 text-emerald-200'
                : 'border-rose-400/35 bg-rose-500/10 text-rose-200'
            }`}
          >
            {omniProbeMsg}
          </div>
        )}
      </section>

      <section className="col-span-12 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
        <div className="flex items-center justify-between">
          <div>
            <h2 className="text-sm font-semibold text-white">智能语音人设与首轮开场白</h2>
            <p className="text-[11px] text-[#9b9b9b]">实时通话接通后自动下发默认坐席音色、首轮开场白、业务目标与后台查询安抚语</p>
          </div>
          <button
            type="button"
            onClick={() => void saveSpeechConfig()}
            className="h-9 rounded-full bg-[#81ff07] px-4 text-xs font-medium text-black font-semibold hover:brightness-105"
          >
            保存人设配置
          </button>
        </div>

        <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">配置名称</FieldLabel>
            <input
              aria-label="配置名称"
              value={cfgName}
              onChange={(e) => setCfgName(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">默认坐席音色</FieldLabel>
            <div className="flex items-center gap-2">
              <select
                aria-label="默认坐席音色"
                value={cfgVoiceId}
                onChange={(e) => setCfgVoiceId(e.target.value)}
                className="h-9 min-w-0 flex-1 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
              >
                <option value="">使用机构默认标准音色</option>
                {activeVoices.map((v) => (
                  <option key={v.id} value={v.id}>
                    {`[${voiceSourceBadge(v.sourceKind).label}] ${v.name} · ${voiceEngineText(v.engineKind)}`}
                  </option>
                ))}
              </select>
              <button
                type="button"
                disabled={!selectedDefaultVoice || previewingId === selectedDefaultVoice.id}
                onClick={() => {
                  if (selectedDefaultVoice) {
                    void previewVoiceWav(selectedDefaultVoice.id, selectedDefaultVoice.name)
                  }
                }}
                className="h-9 shrink-0 rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 text-xs font-medium text-[#c4c4c4] hover:brightness-105/20 disabled:opacity-40"
              >
                {selectedDefaultVoice && previewingId === selectedDefaultVoice.id ? '试听中' : '试听'}
              </button>
            </div>
            {selectedDefaultVoice && (
              <div className="mt-1 flex items-center gap-1.5 text-[11px] text-[#9b9b9b]">
                <span
                  className={`rounded-full border px-1.5 py-0.5 text-[10px] ${voiceSourceBadge(selectedDefaultVoice.sourceKind).cls}`}
                >
                  {voiceSourceBadge(selectedDefaultVoice.sourceKind).label}
                </span>
                <span>{voiceEngineText(selectedDefaultVoice.engineKind)}</span>
              </div>
            )}
          </Field>
          <Field className="flex flex-col gap-1">
            <FieldLabel className="text-[#c4c4c4]">业务沟通目标</FieldLabel>
            <input
              aria-label="业务沟通目标"
              value={cfgObjective}
              onChange={(e) => setCfgObjective(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <Field className="flex flex-col gap-1 md:col-span-2">
            <FieldLabel className="text-[#c4c4c4]">系统人设提示词</FieldLabel>
            <textarea
              aria-label="系统人设提示词"
              rows={2}
              value={cfgPrompt}
              onChange={(e) => setCfgPrompt(e.target.value)}
              className="rounded-lg border border-white/[0.09] bg-white/[0.04] p-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <div className="flex flex-col justify-between gap-2">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">接通首轮开场白</FieldLabel>
              <input
                aria-label="接通首轮开场白"
                value={cfgGreeting}
                onChange={(e) => setCfgGreeting(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">后台查询安抚语</FieldLabel>
              <input
                aria-label="后台查询安抚语"
                value={cfgSoothing}
                onChange={(e) => setCfgSoothing(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
          </div>
        </div>

        <CheckboxField
          label="高合规模式（强制本地语音级联，禁用云端直连）"
          checked={strictCascade}
          onCheckedChange={setStrictCascade}
        />
      </section>

      <Suspense
        fallback={
          <div className="col-span-12 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs text-[#9b9b9b]">
            正在加载三模态音色工坊...
          </div>
        }
      >
        <LazyVoiceStudio
          voices={voices}
          onVoicesRefresh={refreshVoices}
          onVoiceAdded={(voice) => {
            setVoices((prev) => {
              if (prev.some((x) => x.id === voice.id)) {
                return prev.map((x) => (x.id === voice.id ? voice : x))
              }
              return [voice, ...prev]
            })
          }}
          onOpenVault={() => {
            setShowVault(true)
            window.scrollTo?.({ top: 0, behavior: 'smooth' })
          }}
          onSelectDefaultVoice={(voiceId) => setCfgVoiceId(voiceId)}
        />
      </Suspense>

      <section className="col-span-5 flex flex-col gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
        <div className="flex items-center justify-between">
          <h1 className="text-base font-semibold text-white">活体音色与声纹建档</h1>
          <span className="text-xs text-[#9b9b9b]">{isRecording10s ? '采样中' : '就绪'}</span>
        </div>

        <div className="rounded-xl border border-[#81ff07]/40 bg-[#81ff07]/10 p-3 text-xs">
          <div className="text-[#9b9b9b]">10 秒一次性随机活体口令（两分钟内有效）：</div>
          <div className="mt-1 text-sm font-semibold text-[#c4c4c4]">{challengePhrase}</div>
        </div>

        <GlassCard live={isRecording10s} blur={2} tint={0.45} className="h-32 rounded-2xl p-3">
          <div className="flex items-center justify-between text-xs text-[#c4c4c4]">
            <span>麦克风电平与信噪比</span>
            <span className="tabular-nums text-emerald-300">
              {isRecording10s ? `${liveSnrDb.toFixed(1)} dB` : liveSnrDb > 0 ? `${liveSnrDb.toFixed(1)} dB` : '待采样'}
            </span>
          </div>
          <div className="mt-4 flex h-14 items-end gap-1.5">
            {levelBars.map((h, i) => (
              <span
                key={i}
                style={{ height: `${isRecording10s ? h : 18}%` }}
                className="flex-1 rounded-t bg-sky-400/70 transition-all"
              />
            ))}
          </div>
        </GlassCard>

        <GlassButtonGroup size="md">
          <GlassButtonGroupItem onClick={() => void toggleSample()}>
            {isRecording10s ? '结束并建档' : '10 秒活体采样'}
          </GlassButtonGroupItem>
          <GlassButtonGroupItem onClick={replayCapturedPcm}>
            原声复听
          </GlassButtonGroupItem>
          <GlassButtonGroupItem
            onClick={() => {
              const target = activeVoices.find((v) => v.id === cfgVoiceId) ?? activeVoices[0]
              void previewVoiceWav(target?.id ?? '', target?.name)
            }}
          >
            {previewingId ? '试听合成中' : '带水印试听'}
          </GlassButtonGroupItem>
        </GlassButtonGroup>

        <CheckboxField
          label="已签署书面声音授权声明"
          checked={authorized}
          onCheckedChange={setAuthorized}
        />

        <div className="space-y-2 border-t border-white/[0.09] pt-2 text-xs">
          {voices.length === 0 ? (
            <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-3 text-[#9b9b9b]">
              {loadError || '暂无已建档音色'}
            </div>
          ) : (
            voices.map((v) => {
              const badge = voiceSourceBadge(v.sourceKind)
              return (
                <div key={v.id} className="flex items-center justify-between rounded-xl border border-white/[0.09] bg-white/[0.03] px-3 py-2">
                  <div>
                    <div className="flex flex-wrap items-center gap-1.5 font-medium text-white">
                      <span>{v.name}</span>
                      <span className={`rounded-full border px-1.5 py-0.5 text-[10px] ${badge.cls}`}>
                        {badge.label}
                      </span>
                      {v.status === 'revoked' && (
                        <span className="rounded bg-rose-500/20 px-1.5 py-0.5 text-[10px] text-rose-300">已撤权</span>
                      )}
                    </div>
                    <div className="text-[11px] text-[#9b9b9b]">
                      {voiceEngineText(v.engineKind)} · 信噪比 {v.snrDb}dB · 声纹水印已启用
                    </div>
                  </div>
                  <div className="flex items-center gap-1.5">
                    {v.status !== 'revoked' && (
                      <>
                        <button
                          type="button"
                          disabled={previewingId === v.id}
                          onClick={() => void previewVoiceWav(v.id, v.name)}
                          className="rounded border border-[#81ff07]/40 px-2 py-1 text-[#c4c4c4] hover:brightness-105/15 disabled:opacity-50"
                        >
                          {previewingId === v.id ? '播放中' : '试听'}
                        </button>
                        <button
                          type="button"
                          onClick={() => revokeVoice(v)}
                          className="rounded border border-rose-500/30 px-2 py-1 text-rose-300 hover:bg-rose-500/15"
                        >
                          撤权
                        </button>
                      </>
                    )}
                  </div>
                </div>
              )
            })
          )}
        </div>
      </section>

      <section className="col-span-7 flex flex-col justify-between gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
        <div className="space-y-3">
          <div className="flex h-12 items-center justify-between gap-3">
            <h2 className="text-base font-semibold text-white">敏感词转接规则</h2>
            <GlassSearch
              label="检索敏感词条"
              hintText="检索敏感词条"
              onQueryChange={setQuery}
              layers={[
                {
                  value: 'guards',
                  label: '规则',
                  icon: <span className="text-xs">!</span>,
                  items: guards.map((g) => ({ value: g.id, label: `${g.code} ${g.keyword}` })),
                },
              ]}
              className="w-64"
            />
          </div>

          <div className="max-h-52 overflow-y-auto rounded-xl border border-white/[0.09]">
            <table className="w-full text-left text-xs">
              <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                <tr className="h-9">
                  <th className="px-3">规则编码</th>
                  <th className="px-3">拦截词条</th>
                  <th className="px-3">否定豁免</th>
                  <th className="px-3">动作</th>
                  <th className="px-3">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {visibleGuards.length === 0 ? (
                  <tr>
                    <td colSpan={5} className="px-3 py-6 text-center text-[#9b9b9b]">
                      暂无敏感词转接规则
                    </td>
                  </tr>
                ) : (
                  visibleGuards.map((g) => (
                    <tr key={g.id} className="h-9">
                      <td className="px-3 font-mono text-[#81ff07]">{g.code}</td>
                      <td className="px-3 text-white">{g.keyword}</td>
                      <td className="px-3 text-emerald-300">{g.negationGuard ? '前四字否定豁免' : '关闭'}</td>
                      <td className="px-3 text-amber-300">{guardActionLabel(g.action)}</td>
                      <td className="px-3">
                        <button
                          type="button"
                          onClick={() =>
                            openModal({
                              kind: 'confirm_slide',
                              title: `停用敏感词条 ${g.keyword}`,
                              description: '停用后匹配引擎立即更新，可能影响高敏来电转人工策略。',
                              confirmLabel: '向右滑动确认停用',
                              danger: true,
                              onConfirm: async () => {
                                try {
                                  await apiFetch(
                                    'POST',
                                    '/api/v1/guards',
                                    {
                                      id: g.id,
                                      code: g.code,
                                      phrases: [g.keyword],
                                      action: g.action,
                                      enabled: false,
                                    },
                                    true,
                                  )
                                  setGuards((prev) => prev.filter((item) => item.id !== g.id))
                                  notify('敏感词条已停用', g.code, 'success')
                                } catch (err) {
                                  notify('停用失败', formatUserError(err, '敏感词条停用失败，请稍后重试'), 'error')
                                  throw err
                                }
                              },
                            })
                          }
                          className="text-rose-300 hover:underline"
                        >
                          停用
                        </button>
                      </td>
                    </tr>
                  ))
                )}
              </tbody>
            </table>
          </div>

          <div className="grid grid-cols-2 gap-3 text-xs">
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">新增敏感词条</FieldLabel>
              <input
                aria-label="新增敏感词条"
                value={newKeyword}
                onChange={(e) => setNewKeyword(e.target.value)}
                className="h-10 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-rose-400"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">规则测试语句</FieldLabel>
              <div className="flex gap-2">
                <input
                  aria-label="规则测试语句"
                  value={sandboxText}
                  onChange={(e) => setSandboxText(e.target.value)}
                  className="h-10 min-w-0 flex-1 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
                <button
                  type="button"
                  onClick={() => void testSandbox()}
                  className="h-10 rounded-xl border border-white/[0.16] bg-white/[0.06] px-3 text-white hover:bg-white/[0.12]"
                >
                  测试
                </button>
              </div>
            </Field>
          </div>

          <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 py-2 text-xs text-emerald-300">
            {sandboxResult}
          </div>
        </div>

        <div className="flex h-10 items-center justify-between border-t border-white/[0.09] pt-3">
          <span className="text-xs text-[#9b9b9b]">值班应急手机溢出时自动校验按键确认，避免落入语音信箱</span>
          <GlassActionButton
            size="md"
            material="tinted"
            className="bg-rose-600 text-white"
            pendingLabel="发布中"
            successLabel="已发布"
            resetAfter={1000}
            onAction={publishGuards}
          >
            热更新发布规则
          </GlassActionButton>
        </div>
      </section>
    </div>
  )
}
