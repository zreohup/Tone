import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { CheckboxField } from '../../components/controls-gate'
import { displayVoiceName, isVoiceEngineUnconfigured } from '../../components/voice_picker'
import { registerBizErrMap } from '../../err/auth-err'
import { formatUserError } from '../../err/biz-err'

registerBizErrMap({
  voice_engine_not_configured:
    '尚未配置可用的语音合成引擎，请先前往「模型与语音凭据金库」完成引擎地址与密钥配置后再试听或定制。',
})
import { apiFetch, fetchBlobWithPoP } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'

export type VoiceSourceKind = 'preset' | 'designed' | 'cloned'

export interface StudioVoiceItem {
  id: string
  name: string
  role: 'tts_clone' | 'verify_subject'
  status: 'ready' | 'sampling' | 'revoked'
  sourceKind: VoiceSourceKind
  engineKind: string
  speakerRef: string
  gender: string
  lang: string
  tags: string[]
  fallbackId?: string
  snrDb: number
  werAccuracyPct: number
  authDocHash: string
  watermarkTag: string
}

export interface CatalogVoiceItem {
  catalog_key: string
  engine_kind: string
  speaker_ref: string
  name: string
  gender: string
  lang: string
  tags: string[]
  sample_text: string
  target_model?: string
  engine_ready: boolean
  adopted_voice_id?: string
}

interface DesignCandidateItem {
  index: number
  preview_wav_b64: string
  sample_rate?: number
  duration_ms?: number
  snr_db?: number
  speaker_ref?: string
  target_model?: string
}

interface DesignResponse {
  design_token?: string
  engine_kind?: string
  expires_in?: number
  expires_in_sec?: number
  candidates?: DesignCandidateItem[]
}

interface VoiceStudioProps {
  voices: StudioVoiceItem[]
  onVoicesRefresh: () => Promise<void> | void
  onVoiceAdded: (voice: StudioVoiceItem) => void
  onOpenVault?: () => void
  onSelectDefaultVoice?: (voiceId: string) => void
}

type StudioTab = 'catalog' | 'design' | 'clone'

const LOCAL_ENGINES = new Set(['local_voxcpm', 'local_ming', 'local_qwen3', 'local_moss', 'local_cosy', 'openai_tts'])
const CLOUD_ENGINES = new Set(['minimax_cloud', 'bailian_cloud', 'doubao_cloud', 'moss_cloud'])

const ENGINE_META: Record<string, { label: string; group: 'local' | 'cloud'; designCapable: boolean }> = {
  local_voxcpm: { label: 'VoxCPM2 本地高保真语音', group: 'local', designCapable: true },
  local_ming: { label: '蚂蚁百灵本地轻量语音', group: 'local', designCapable: true },
  local_qwen3: { label: '本地千问语音', group: 'local', designCapable: true },
  local_moss: { label: '本地开源语音', group: 'local', designCapable: true },
  local_cosy: { label: '本地级联合成', group: 'local', designCapable: true },
  openai_tts: { label: '标准兼容语音服务', group: 'local', designCapable: true },
  minimax_cloud: { label: 'MiniMax 云端语音', group: 'cloud', designCapable: true },
  bailian_cloud: { label: '百炼云端语音', group: 'cloud', designCapable: true },
  doubao_cloud: { label: '豆包云端语音', group: 'cloud', designCapable: true },
  moss_cloud: { label: 'MOSS 实时语音', group: 'cloud', designCapable: true },
}

const ENTERPRISE_PROMPT_CAPSULES: Array<{
  title: string
  gender: 'female' | 'male' | 'neutral'
  prompt: string
  preview: string
}> = [
  {
    title: '知性政务导办女声',
    gender: 'female',
    prompt: '30岁左右知性专业女声，普通话标准清晰，语速适中，沉着耐心，适合政务办事指引与政策咨询。',
    preview: '您好，欢迎致电政务服务热线，请问您要咨询哪一项业务办理流程？',
  },
  {
    title: '沉稳政策宣讲男声',
    gender: 'male',
    prompt: '38岁左右沉稳厚重男声，吐字清晰有力，节奏平稳庄重，适合政策宣讲与正式通知播报。',
    preview: '各位市民朋友您好，现为您播报最新惠民服务政策办理要点，请您留意收听。',
  },
  {
    title: '亲和社区回访女声',
    gender: 'female',
    prompt: '28岁左右亲切柔和女声，带自然微笑感，语气温暖耐听，适合社区服务回访与满意度调研。',
    preview: '您好，这里是社区综合服务中心，想向您回访近期服务办理的满意情况。',
  },
  {
    title: '干练企服专员男声',
    gender: 'male',
    prompt: '32岁左右干练利落男声，声音清爽明亮，条理清晰，适合企业服务受理与工单进度沟通。',
    preview: '您好，您的企业服务工单已进入加急处理阶段，预计今日下午反馈结果。',
  },
  {
    title: '明快通知确认女声',
    gender: 'female',
    prompt: '26岁左右明快清亮女声，发音干脆利落，语速略快而不急躁，适合预约提醒与信息核对确认。',
    preview: '您好，提醒您明日上午九点半有已确认的窗口预约，请提前携带有效证件。',
  },
  {
    title: '温暖客诉安抚女声',
    gender: 'female',
    prompt: '35岁左右温和包容女声，语调低柔舒缓，富有同理心，适合客户情绪安抚与争议协调。',
    preview: '非常理解您的心情，请您放心，我已为您登记优先核查并第一时间跟进回复。',
  },
]

export function sourceKindLabel(kind?: string): string {
  if (kind === 'preset') return '预置'
  if (kind === 'designed') return '一句话定制'
  return '真人克隆'
}

export function engineKindLabel(kind?: string): string {
  if (!kind) return '本地合成'
  return ENGINE_META[kind]?.label ?? '语音合成引擎'
}

function genderLabel(gender?: string): string {
  if (gender === 'female') return '女声'
  if (gender === 'male') return '男声'
  if (gender === 'neutral') return '中性'
  return '通用'
}

function decodeBase64ToWavUrl(b64: string): string {
  const clean = (b64 || '').replace(/^data:audio\/[a-z0-9.+-]+;base64,/i, '').trim()
  if (!clean) return ''
  const bin = atob(clean)
  const bytes = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i += 1) {
    bytes[i] = bin.charCodeAt(i)
  }
  const blob = new Blob([bytes], { type: 'audio/wav' })
  return URL.createObjectURL(blob)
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

export default function VoiceStudio({
  voices,
  onVoicesRefresh,
  onVoiceAdded,
  onOpenVault,
  onSelectDefaultVoice,
}: VoiceStudioProps) {
  const { notify } = useAppStore()
  const [activeTab, setActiveTab] = useState<StudioTab>('catalog')

  // Tab 1: Official Preset Catalog
  const [catalog, setCatalog] = useState<CatalogVoiceItem[]>([])
  const [catalogLoading, setCatalogLoading] = useState(false)
  const [catalogError, setCatalogError] = useState('')
  const [genderFilter, setGenderFilter] = useState<string>('all')
  const [langFilter, setLangFilter] = useState<string>('all')
  const [tagFilter, setTagFilter] = useState<string>('all')
  const [previewingKey, setPreviewingKey] = useState('')
  const [adoptingKey, setAdoptingKey] = useState('')
  const [engineConfigNotice, setEngineConfigNotice] = useState('')

  // Tab 2: One-Sentence Voice Design
  const [designEngine, setDesignEngine] = useState<string>('local_qwen3')
  const [designGender, setDesignGender] = useState<'female' | 'male' | 'neutral'>('female')
  const [designLang, setDesignLang] = useState<string>('zh-CN')
  const [voicePrompt, setVoicePrompt] = useState(ENTERPRISE_PROMPT_CAPSULES[0].prompt)
  const [previewText, setPreviewText] = useState(ENTERPRISE_PROMPT_CAPSULES[0].preview)
  const [designVoiceName, setDesignVoiceName] = useState('专属定制坐席音色')
  const [emoAlpha, setEmoAlpha] = useState('0.28')
  const [cfmSteps, setCfmSteps] = useState('25')
  const [mingMode, setMingMode] = useState<'attribute' | 'freeform'>('attribute')
  const [designing, setDesigning] = useState(false)
  const [designToken, setDesignToken] = useState('')
  const [candidates, setCandidates] = useState<Array<DesignCandidateItem & { blobUrl: string }>>([])
  const [playingCandIdx, setPlayingCandIdx] = useState<number | null>(null)
  const [committingIdx, setCommittingIdx] = useState<number | null>(null)

  // Tab 3: Live Authorized Voice Clone
  const [cloneName, setCloneName] = useState('新注册真人克隆音色')
  const [cloneAuthHash, setCloneAuthHash] = useState('')
  const [cloneChallenge, setCloneChallenge] = useState('点击开始采样后自动获取动态口令')
  const [cloneRecording, setCloneRecording] = useState(false)
  const [cloneSnrDb, setCloneSnrDb] = useState(0)
  const [cloneBars, setCloneBars] = useState<number[]>(Array.from({ length: 12 }, () => 18))
  const [cloneAuthorized, setCloneAuthorized] = useState(false)

  const audioRef = useRef<HTMLAudioElement | null>(null)
  const activeObjectUrlRef = useRef<string>('')
  const mediaStreamRef = useRef<MediaStream | null>(null)
  const audioCtxRef = useRef<AudioContext | null>(null)
  const processorRef = useRef<ScriptProcessorNode | null>(null)
  const pcmChunksRef = useRef<Float32Array[]>([])
  const sampleRateRef = useRef<number>(16000)
  const stopTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const capturedPcmRef = useRef<Int16Array | null>(null)

  const stopAudio = () => {
    if (audioRef.current) {
      audioRef.current.pause()
      audioRef.current = null
    }
    if (activeObjectUrlRef.current) {
      URL.revokeObjectURL(activeObjectUrlRef.current)
      activeObjectUrlRef.current = ''
    }
    setPreviewingKey('')
    setPlayingCandIdx(null)
  }

  const stopCloneMic = () => {
    if (stopTimerRef.current) {
      clearTimeout(stopTimerRef.current)
      stopTimerRef.current = null
    }
    if (processorRef.current) {
      try {
        processorRef.current.disconnect()
      } catch {
        // ignore disconnect failure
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

  const loadCatalog = async () => {
    setCatalogLoading(true)
    setCatalogError('')
    try {
      const res = await apiFetch<{
        items?: CatalogVoiceItem[]
        voices?: CatalogVoiceItem[]
        catalog?: CatalogVoiceItem[]
      }>('GET', '/api/v1/voices/catalog?engine=all', undefined, true)
      const list = res.items ?? res.voices ?? res.catalog ?? []
      setCatalog(list)
      const readyEngine = list.find((c) => c.engine_ready)?.engine_kind
      if (readyEngine && ENGINE_META[readyEngine]?.designCapable) {
        setDesignEngine((prev) => {
          const prevReady = list.some((c) => c.engine_kind === prev && c.engine_ready)
          return prevReady ? prev : readyEngine
        })
      }
    } catch (err) {
      setCatalogError(formatUserError(err, '官方预置音色目录加载失败，请稍后重试'))
    } finally {
      setCatalogLoading(false)
    }
  }

  useEffect(() => {
    void loadCatalog()
    return () => {
      stopAudio()
      stopCloneMic()
    }
  }, [])

  useEffect(() => {
    return () => {
      for (const c of candidates) {
        if (c.blobUrl) URL.revokeObjectURL(c.blobUrl)
      }
    }
  }, [candidates])

  const engineReadiness = useMemo(() => {
    const map: Record<string, boolean> = {}
    for (const k of Object.keys(ENGINE_META)) map[k] = false
    for (const item of catalog) {
      if (item.engine_ready) map[item.engine_kind] = true
    }
    return map
  }, [catalog])

  const availableLangs = useMemo(() => {
    const set = new Set<string>()
    for (const item of catalog) {
      if (item.lang) set.add(item.lang)
    }
    return Array.from(set).sort()
  }, [catalog])

  const availableTags = useMemo(() => {
    const set = new Set<string>()
    for (const item of catalog) {
      for (const t of item.tags ?? []) {
        if (t.trim()) set.add(t.trim())
      }
    }
    return Array.from(set).slice(0, 16)
  }, [catalog])

  const filteredCatalog = useMemo(() => {
    return catalog.filter((item) => {
      if (genderFilter !== 'all' && item.gender !== genderFilter) return false
      if (langFilter !== 'all' && item.lang !== langFilter) return false
      if (tagFilter !== 'all' && !(item.tags ?? []).includes(tagFilter)) return false
      return true
    })
  }, [catalog, genderFilter, langFilter, tagFilter])

  const localCatalog = useMemo(
    () => filteredCatalog.filter((item) => LOCAL_ENGINES.has(item.engine_kind)),
    [filteredCatalog],
  )
  const cloudCatalog = useMemo(
    () => filteredCatalog.filter((item) => CLOUD_ENGINES.has(item.engine_kind)),
    [filteredCatalog],
  )

  const handleCatalogPreview = async (item: CatalogVoiceItem) => {
    const key = item.catalog_key || `${item.engine_kind}:${item.speaker_ref}`
    if (previewingKey === key) {
      stopAudio()
      return
    }
    stopAudio()
    setEngineConfigNotice('')
    setPreviewingKey(key)
    const labelName = displayVoiceName(item.name, item.speaker_ref)
    try {
      const { blob } = await fetchBlobWithPoP('POST', '/api/v1/voices/catalog/preview', {
        engine_kind: item.engine_kind,
        speaker_ref: item.speaker_ref,
        target_model: item.target_model || undefined,
        text: item.sample_text || '您好，这是带合规水印保护的官方预置音色试听测试。',
      })
      const url = URL.createObjectURL(blob)
      activeObjectUrlRef.current = url
      const audio = new Audio(url)
      audioRef.current = audio
      audio.onended = () => {
        stopAudio()
      }
      audio.onerror = () => {
        stopAudio()
      }
      await audio.play()
      notify('正在试听预置音色', `${labelName}（已嵌入合规水印）`, 'info')
    } catch (err) {
      stopAudio()
      const msg = formatUserError(err, '请确认对应语音合成引擎已就绪后重试')
      if (isVoiceEngineUnconfigured(err) || !item.engine_ready) {
        setEngineConfigNotice(msg)
      }
      notify('预置音色试听失败', msg, 'error')
    }
  }

  const handleAdoptPreset = async (item: CatalogVoiceItem) => {
    const key = item.catalog_key || `${item.engine_kind}:${item.speaker_ref}`
    const labelName = displayVoiceName(item.name, item.speaker_ref)
    setAdoptingKey(key)
    try {
      const res = await apiFetch<{
        id?: string
        voice?: { id?: string; name?: string; engine_kind?: string; speaker_ref?: string }
      }>(
        'POST',
        '/api/v1/voices/adopt-preset',
        {
          engine_kind: item.engine_kind,
          speaker_ref: item.speaker_ref,
          name: labelName,
          gender: item.gender || 'female',
          lang: item.lang || 'zh-CN',
          tags: item.tags ?? [],
          target_model: item.target_model || undefined,
          preview_text: item.sample_text || undefined,
        },
        true,
      )
      const voiceId = res.voice?.id || res.id || `vc_preset_${Date.now()}`
      setCatalog((prev) =>
        prev.map((c) =>
          (c.catalog_key || `${c.engine_kind}:${c.speaker_ref}`) === key
            ? { ...c, adopted_voice_id: voiceId }
            : c,
        ),
      )
      onVoiceAdded({
        id: voiceId,
        name: res.voice?.name || labelName,
        role: 'tts_clone',
        status: 'ready',
        sourceKind: 'preset',
        engineKind: item.engine_kind,
        speakerRef: item.speaker_ref,
        gender: item.gender || 'female',
        lang: item.lang || 'zh-CN',
        tags: item.tags ?? [],
        snrDb: 30,
        werAccuracyPct: 98,
        authDocHash: '',
        watermarkTag: '声纹保护水印',
      })
      notify('预置音色已选用至本组织', `${labelName} 已立即可用于坐席与路由绑定`, 'success')
      await onVoicesRefresh()
    } catch (err) {
      notify('选用预置音色失败', formatUserError(err, '无法将官方预置音色纳管至本组织'), 'error')
    } finally {
      setAdoptingKey('')
    }
  }

  const handleGenerateDesign = async () => {
    if (!voicePrompt.trim()) {
      notify('请填写音色特征描述', '可点击上方快捷模板或自行描述性别、年龄、语气与语速', 'info')
      return
    }
    stopAudio()
    setEngineConfigNotice('')
    setDesigning(true)
    try {
      const metaPayload: Record<string, unknown> = {}
      if (designEngine === 'openai_tts') {
        const alpha = Number(emoAlpha)
        const steps = Number(cfmSteps)
        if (Number.isFinite(alpha) && alpha > 0) metaPayload.emo_alpha = alpha
        if (Number.isFinite(steps) && steps > 0) metaPayload.cfm_steps = Math.round(steps)
      }
      if (designEngine === 'local_ming' && mingMode === 'freeform') {
        metaPayload.ming_mode = 'freeform'
      }
      const res = await apiFetch<DesignResponse>(
        'POST',
        '/api/v1/voices/design',
        {
          engine_kind: designEngine,
          voice_prompt: designEngine === 'local_ming' && mingMode === 'freeform' ? '' : voicePrompt.trim(),
          preview_text: previewText.trim() || '您好，欢迎致电智能语音服务中心，请问有什么可以帮您？',
          gender: designEngine === 'local_ming' && mingMode === 'freeform' ? undefined : designGender,
          lang: designLang,
          candidates: 3,
          meta: Object.keys(metaPayload).length > 0 ? metaPayload : undefined,
        },
        true,
      )
      const rawList = Array.isArray(res.candidates) ? res.candidates : []
      if (rawList.length === 0) {
        notify('未生成候选音色', '请调整描述词或切换已就绪的语音引擎后重试', 'error')
        return
      }
      const next = rawList.map((c, idx) => ({
        ...c,
        index: typeof c.index === 'number' ? c.index : idx,
        blobUrl: decodeBase64ToWavUrl(c.preview_wav_b64),
      }))
      setCandidates((prev) => {
        for (const old of prev) {
          if (old.blobUrl) URL.revokeObjectURL(old.blobUrl)
        }
        return next
      })
      setDesignToken(res.design_token ?? '')
      notify('候选音色生成完成', `已生成 ${next.length} 组带合规水印候选试听片段`, 'success')
    } catch (err) {
      const msg = formatUserError(err, '当前引擎暂不支持或未配置完成，请核对语音引擎配置')
      if (isVoiceEngineUnconfigured(err) || !selectedEngineReady) {
        setEngineConfigNotice(msg)
      }
      notify('音色设计生成失败', msg, 'error')
    } finally {
      setDesigning(false)
    }
  }

  const handlePlayCandidate = async (cand: DesignCandidateItem & { blobUrl: string }) => {
    if (playingCandIdx === cand.index) {
      stopAudio()
      return
    }
    if (!cand.blobUrl) {
      notify('试听音频不可用', '该候选片段缺少有效音频数据', 'error')
      return
    }
    stopAudio()
    setPlayingCandIdx(cand.index)
    try {
      const audio = new Audio(cand.blobUrl)
      audioRef.current = audio
      audio.onended = () => setPlayingCandIdx((prev) => (prev === cand.index ? null : prev))
      audio.onerror = () => setPlayingCandIdx((prev) => (prev === cand.index ? null : prev))
      await audio.play()
    } catch (err) {
      setPlayingCandIdx(null)
      notify('候选音色播放失败', formatUserError(err, '浏览器未能播放该候选试听音频'), 'error')
    }
  }

  const handleCommitCandidate = async (cand: DesignCandidateItem & { blobUrl: string }) => {
    if (!designToken) {
      notify('设计会话已失效', '请重新点击生成候选音色后再定稿保存', 'error')
      return
    }
    setCommittingIdx(cand.index)
    try {
      const finalName = designVoiceName.trim() || `定制音色 ${cand.index + 1}`
      const res = await apiFetch<{
        id?: string
        voice?: { id?: string; name?: string; engine_kind?: string; speaker_ref?: string }
      }>(
        'POST',
        '/api/v1/voices/design/commit',
        {
          design_token: designToken,
          candidate_index: cand.index,
          name: finalName,
          gender: designGender,
          lang: designLang,
          tags: ['一句话定制'],
        },
        true,
      )
      const voiceId = res.voice?.id || res.id || `vc_design_${Date.now()}`
      onVoiceAdded({
        id: voiceId,
        name: res.voice?.name || finalName,
        role: 'tts_clone',
        status: 'ready',
        sourceKind: 'designed',
        engineKind: designEngine,
        speakerRef: res.voice?.speaker_ref || cand.speaker_ref || voiceId,
        gender: designGender,
        lang: designLang,
        tags: ['一句话定制'],
        snrDb: cand.snr_db ?? 28,
        werAccuracyPct: 97,
        authDocHash: '',
        watermarkTag: '声纹保护水印',
      })
      onSelectDefaultVoice?.(voiceId)
      notify('专属音色已定稿入库', `${finalName} 已保存为本组织专属音色`, 'success')
      await onVoicesRefresh()
    } catch (err) {
      notify('音色定稿保存失败', formatUserError(err, '候选音频可能已过期，请重新生成后定稿'), 'error')
    } finally {
      setCommittingIdx(null)
    }
  }

  const finishCloneEnrollment = async (phrase: string) => {
    stopCloneMic()
    setCloneRecording(false)
    const chunks = pcmChunksRef.current
    const inRate = sampleRateRef.current
    const targetRate = 16000
    const pcm16 = downsampleToInt16(chunks, inRate, targetRate)
    capturedPcmRef.current = pcm16
    const snrDb = computeSnrDb(chunks)
    setCloneSnrDb(snrDb)

    if (!cloneAuthorized) {
      notify('请先勾选书面授权声明', '真人声纹克隆必须绑定书面授权确认', 'error')
      return
    }
    if (snrDb < 15) {
      notify('环境信噪比未达标', `当前信噪比 ${snrDb.toFixed(1)} dB，需达到 15.0 dB 以上`, 'error')
      return
    }
    if (pcm16.length === 0) {
      notify('未采集到有效麦克风音频', '请确认已授予麦克风权限并清晰朗读口令', 'error')
      return
    }

    try {
      const pcmB64 = int16ToBase64(pcm16)
      const finalName = cloneName.trim() || '新注册真人克隆音色'
      const res = await apiFetch<{ id?: string; snr_db?: number; wer_accuracy_pct?: number; auth_doc_hash?: string }>(
        'POST',
        '/api/v1/voices/enroll',
        {
          name: finalName,
          phrase,
          role: 'tts_clone',
          source_kind: 'cloned',
          sample_rate: targetRate,
          pcm_b64: pcmB64,
          snr_db: snrDb,
          auth_doc_hash: cloneAuthHash.trim() || undefined,
          enabled: true,
        },
        true,
      )
      onVoiceAdded({
        id: res.id || `vc_clone_${Date.now()}`,
        name: finalName,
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
        authDocHash: res.auth_doc_hash || cloneAuthHash.trim() || 'verified',
        watermarkTag: '声纹保护水印',
      })
      notify('真人声纹克隆建档完成', `已通过活体口令与信噪比核验（${(res.snr_db ?? snrDb).toFixed(1)} dB）`, 'success')
      await onVoicesRefresh()
    } catch (err) {
      notify('声纹克隆建档失败', formatUserError(err, '活体核验未通过，请在安静环境下重新朗读口令'), 'error')
    }
  }

  const toggleCloneSample = async () => {
    if (cloneRecording) {
      await finishCloneEnrollment(cloneChallenge)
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
    setCloneChallenge(nextPhrase)

    if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
      notify('麦克风不可用', '当前运行环境不支持麦克风采样，请确认使用 HTTPS 安全连接', 'error')
      return
    }
    try {
      const stream = await navigator.mediaDevices.getUserMedia({
        audio: { sampleRate: 16000, channelCount: 1, echoCancellation: true, noiseSuppression: true },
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
        setCloneBars(bars)
        setCloneSnrDb(computeSnrDb(pcmChunksRef.current.slice(-12)))
      }

      source.connect(analyser)
      analyser.connect(processor)
      processor.connect(ctx.destination)

      setCloneRecording(true)
      notify('10 秒活体采样已开始', '请清晰朗读一次性动态口令', 'info')
      stopTimerRef.current = setTimeout(() => {
        void finishCloneEnrollment(nextPhrase)
      }, 10_000)
    } catch (err) {
      notify('麦克风采样启动失败', formatUserError(err, '请检查系统与浏览器麦克风授权设置'), 'error')
    }
  }

  const replayClonePcm = () => {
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
    notify('原声复听', '正在回放刚才录制的活体采样音频', 'info')
  }

  const renderCatalogCard = (item: CatalogVoiceItem) => {
    const key = item.catalog_key || `${item.engine_kind}:${item.speaker_ref}`
    const isLocal = LOCAL_ENGINES.has(item.engine_kind)
    const isPreviewing = previewingKey === key
    const isAdopting = adoptingKey === key
    const adoptedId =
      item.adopted_voice_id ||
      voices.find(
        (v) =>
          v.status !== 'revoked' &&
          v.sourceKind === 'preset' &&
          v.engineKind === item.engine_kind &&
          v.speakerRef === item.speaker_ref,
      )?.id

    const statusBadge = item.engine_ready
      ? isLocal
        ? { text: '本地就绪', cls: 'bg-emerald-500/20 text-emerald-300 border-emerald-400/30' }
        : { text: '云端就绪', cls: 'bg-[#81ff07]/10 text-[#81ff07] border-[#81ff07]/40' }
      : { text: '需先配置引擎', cls: 'bg-amber-500/15 text-amber-300 border-amber-400/30' }

    return (
      <div
        key={key}
        className="flex flex-col justify-between gap-2.5 rounded-xl border border-white/[0.09] bg-white/[0.03] p-3"
      >
        <div className="space-y-1.5">
          <div className="flex items-start justify-between gap-2">
            <div className="min-w-0">
              <div className="truncate text-sm font-semibold text-white">
                {displayVoiceName(item.name, item.speaker_ref)}
              </div>
              <div className="mt-0.5 text-[11px] text-[#9b9b9b]">
                {engineKindLabel(item.engine_kind)} · {genderLabel(item.gender)} · {item.lang || 'zh-CN'}
              </div>
            </div>
            <span className={`shrink-0 rounded-full border px-2 py-0.5 text-[10px] font-medium ${statusBadge.cls}`}>
              {statusBadge.text}
            </span>
          </div>

          {item.tags && item.tags.length > 0 && (
            <div className="flex flex-wrap gap-1">
              {item.tags.slice(0, 4).map((tag) => (
                <span
                  key={tag}
                  className="rounded bg-white/[0.06] px-1.5 py-0.5 text-[10px] text-[#c4c4c4]"
                >
                  {tag}
                </span>
              ))}
            </div>
          )}

          {item.sample_text && (
            <p className="line-clamp-2 text-[11px] leading-relaxed text-[#9b9b9b]">{item.sample_text}</p>
          )}
        </div>

        <div className="flex items-center gap-2 pt-1">
          <button
            type="button"
            onClick={() => void handleCatalogPreview(item)}
            className="flex-1 rounded-lg border border-sky-400/35 bg-[#81ff07]/10 px-2.5 py-1.5 text-xs font-medium text-[#c4c4c4] hover:brightness-105/20"
          >
            {isPreviewing ? '停止试听' : '一键试听'}
          </button>
          {adoptedId ? (
            <span className="inline-flex items-center justify-center rounded-lg border border-emerald-400/30 bg-emerald-500/15 px-3 py-1.5 text-xs font-medium text-emerald-300">
              已选用
            </span>
          ) : (
            <button
              type="button"
              disabled={isAdopting}
              onClick={() => void handleAdoptPreset(item)}
              className="flex-1 rounded-lg bg-[#81ff07] px-2.5 py-1.5 text-xs font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
            >
              {isAdopting ? '选用中' : '选用至本组织'}
            </button>
          )}
        </div>
      </div>
    )
  }

  const selectedEngineReady = Boolean(engineReadiness[designEngine])
  const clonedVoicesCount = voices.filter((v) => v.status !== 'revoked' && v.sourceKind === 'cloned').length

  return (
    <section
      data-testid="voice-studio"
      className="col-span-12 space-y-4 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-white/[0.09] pb-3">
        <div>
          <h2 className="text-base font-semibold text-white">三模态音色工坊</h2>
          <p className="mt-0.5 text-[11px] text-[#9b9b9b]">
            支持免录音官方预置选用、一句话自然语言音色定制，以及 10 秒活体授权声纹克隆
          </p>
        </div>

        <div className="flex items-center gap-1.5 rounded-xl border border-white/[0.09] bg-white/[0.04] p-1" role="tablist" aria-label="音色工坊模式切换">
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'catalog'}
            onClick={() => setActiveTab('catalog')}
            className={`rounded-lg px-3 py-1.5 text-xs font-medium transition-colors ${
              activeTab === 'catalog'
                ? 'bg-[#81ff07] font-semibold text-black'
                : 'text-[#c4c4c4] hover:bg-white/[0.06] hover:text-black font-semibold'
            }`}
          >
            官方预置音色库
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'design'}
            onClick={() => setActiveTab('design')}
            className={`rounded-lg px-3 py-1.5 text-xs font-medium transition-colors ${
              activeTab === 'design'
                ? 'bg-[#81ff07] font-semibold text-black'
                : 'text-[#c4c4c4] hover:bg-white/[0.06] hover:text-black font-semibold'
            }`}
          >
            一句话音色设计
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'clone'}
            onClick={() => setActiveTab('clone')}
            className={`rounded-lg px-3 py-1.5 text-xs font-medium transition-colors ${
              activeTab === 'clone'
                ? 'bg-[#81ff07] font-semibold text-black'
                : 'text-[#c4c4c4] hover:bg-white/[0.06] hover:text-black font-semibold'
            }`}
          >
            真人授权声纹克隆
          </button>
        </div>
      </div>

      {engineConfigNotice && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-400/35 bg-amber-500/10 px-3 py-2 text-amber-100"
        >
          <span>{engineConfigNotice}</span>
          <div className="flex items-center gap-2">
            {onOpenVault && (
              <button
                type="button"
                onClick={onOpenVault}
                className="rounded-lg border border-amber-300/40 bg-amber-400/15 px-2.5 py-1 text-xs font-medium text-amber-100 hover:bg-amber-400/25"
              >
                前往配置模型与语音引擎
              </button>
            )}
            <button
              type="button"
              onClick={() => setEngineConfigNotice('')}
              className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-2 py-1 text-xs text-white/85 hover:bg-white/[0.1]"
            >
              关闭提示
            </button>
          </div>
        </div>
      )}

      {activeTab === 'catalog' && (
        <div className="space-y-4">
          <div className="flex flex-wrap items-end justify-between gap-3">
            <div className="flex flex-wrap items-end gap-3">
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">性别筛选</FieldLabel>
                <select
                  aria-label="性别筛选"
                  value={genderFilter}
                  onChange={(e) => setGenderFilter(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
                >
                  <option value="all">全部性别</option>
                  <option value="female">女声</option>
                  <option value="male">男声</option>
                  <option value="neutral">中性</option>
                </select>
              </Field>

              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">语种筛选</FieldLabel>
                <select
                  aria-label="语种筛选"
                  value={langFilter}
                  onChange={(e) => setLangFilter(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
                >
                  <option value="all">全部语种</option>
                  {availableLangs.map((lang) => (
                    <option key={lang} value={lang}>
                      {lang}
                    </option>
                  ))}
                </select>
              </Field>

              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">场景标签</FieldLabel>
                <select
                  aria-label="场景标签"
                  value={tagFilter}
                  onChange={(e) => setTagFilter(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
                >
                  <option value="all">全部标签</option>
                  {availableTags.map((tag) => (
                    <option key={tag} value={tag}>
                      {tag}
                    </option>
                  ))}
                </select>
              </Field>
            </div>

            <button
              type="button"
              disabled={catalogLoading}
              onClick={() => void loadCatalog()}
              className="h-9 rounded-lg border border-white/[0.16] bg-white/[0.05] px-3 text-white/85 hover:bg-white/[0.1] disabled:opacity-50"
            >
              {catalogLoading ? '刷新目录中' : '刷新预置目录'}
            </button>
          </div>

          {catalogError && (
            <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-rose-200">
              {catalogError}
            </div>
          )}

          {catalogLoading && catalog.length === 0 ? (
            <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-6 text-center text-[#9b9b9b]">
              正在加载官方预置音色目录...
            </div>
          ) : (
            <div className="space-y-4">
              <div className="space-y-2">
                <div className="flex items-center justify-between">
                  <h3 className="text-sm font-semibold text-emerald-300">本地离线可用</h3>
                  <span className="text-[11px] text-[#9b9b9b]">共 {localCatalog.length} 款离线音色，零外网依赖</span>
                </div>
                {localCatalog.length === 0 ? (
                  <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-[#9b9b9b]">
                    当前筛选条件下暂无本地离线预置音色
                  </div>
                ) : (
                  <div className="grid grid-cols-1 gap-3 md:grid-cols-2 lg:grid-cols-3">
                    {localCatalog.map(renderCatalogCard)}
                  </div>
                )}
              </div>

              <div className="space-y-2 border-t border-white/[0.09] pt-3">
                <div className="flex items-center justify-between">
                  <h3 className="text-sm font-semibold text-[#81ff07]">云端高表现力</h3>
                  <span className="text-[11px] text-[#9b9b9b]">共 {cloudCatalog.length} 款云端音色，支持自动本地降级</span>
                </div>
                {cloudCatalog.length === 0 ? (
                  <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-[#9b9b9b]">
                    当前筛选条件下暂无云端高表现力预置音色
                  </div>
                ) : (
                  <div className="grid grid-cols-1 gap-3 md:grid-cols-2 lg:grid-cols-3">
                    {cloudCatalog.map(renderCatalogCard)}
                  </div>
                )}
              </div>
            </div>
          )}
        </div>
      )}

      {activeTab === 'design' && (
        <div className="space-y-4">
          <div className="space-y-2">
            <div className="text-xs font-medium text-[#c4c4c4]">选择语音设计引擎</div>
            <div className="grid grid-cols-2 gap-2 md:grid-cols-5">
              {Object.entries(ENGINE_META).map(([kind, meta]) => {
                const ready = Boolean(engineReadiness[kind])
                const selected = designEngine === kind
                return (
                  <button
                    key={kind}
                    type="button"
                    onClick={() => setDesignEngine(kind)}
                    className={`flex flex-col items-start gap-1 rounded-xl border p-2.5 text-left transition-colors ${
                      selected
                        ? 'border-sky-400 bg-[#81ff07]/10 text-black font-semibold'
                        : 'border-white/[0.09] bg-white/[0.03] text-[#c4c4c4] hover:bg-white/[0.06]'
                    }`}
                  >
                    <span className="font-medium">{meta.label}</span>
                    <span
                      className={`rounded-full px-1.5 py-0.5 text-[10px] ${
                        ready
                          ? meta.group === 'local'
                            ? 'bg-emerald-500/20 text-emerald-300'
                            : 'bg-[#81ff07]/10 text-[#81ff07]'
                          : 'bg-amber-500/15 text-amber-300'
                      }`}
                    >
                      {ready ? (meta.group === 'local' ? '本地就绪' : '云端就绪') : '需先配置引擎'}
                    </span>
                  </button>
                )
              })}
            </div>

            {!selectedEngineReady && (
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-400/30 bg-amber-500/10 px-3 py-2 text-amber-200">
                <span>
                  当前所选引擎尚未就绪，请先前往「模型与语音引擎」完成服务地址与密钥配置，或切换至已就绪引擎。
                </span>
                {onOpenVault && (
                  <button
                    type="button"
                    onClick={onOpenVault}
                    className="rounded-lg border border-amber-300/40 bg-amber-400/15 px-2.5 py-1 text-xs font-medium text-amber-100 hover:bg-amber-400/25"
                  >
                    前往配置模型与语音引擎
                  </button>
                )}
              </div>
            )}

            {designEngine === 'openai_tts' && (
              <div className="space-y-2.5 rounded-xl border border-amber-400/30 bg-amber-500/10 p-3 text-amber-100">
                <div className="text-[11px] leading-relaxed">
                  商用许可提示：标准兼容语音服务可对接 IndexTTS-2.5、ZONOS3-Mini 与 voicebox 节点。选用 IndexTTS-2.5 兼容节点前请确认商用营收阈值与授权条款。
                </div>
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-white/85">情绪细腻度（建议 0.25 至 0.30）</FieldLabel>
                    <input
                      aria-label="情绪细腻度"
                      type="number"
                      min="0.10"
                      max="0.60"
                      step="0.02"
                      value={emoAlpha}
                      onChange={(e) => setEmoAlpha(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.16] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-white/85">音质精细度（数值越高细节越丰富）</FieldLabel>
                    <input
                      aria-label="音质精细度"
                      type="number"
                      min="10"
                      max="40"
                      step="1"
                      value={cfmSteps}
                      onChange={(e) => setCfmSteps(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.16] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                </div>
              </div>
            )}

            {designEngine === 'local_ming' && (
              <div className="space-y-2 rounded-xl border border-[#81ff07]/40 bg-[#81ff07]/10 p-3 text-black font-semibold">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="font-medium text-white">蚂蚁百灵表达模式（二者互斥）</span>
                  <div className="flex gap-1.5">
                    <button
                      type="button"
                      onClick={() => setMingMode('attribute')}
                      className={`rounded-lg px-2.5 py-1 text-[11px] font-medium ${
                        mingMode === 'attribute'
                          ? 'bg-[#81ff07] font-semibold text-black'
                          : 'border border-white/[0.16] bg-white/[0.05] text-[#c4c4c4]'
                      }`}
                    >
                      音色属性定制
                    </button>
                    <button
                      type="button"
                      onClick={() => setMingMode('freeform')}
                      className={`rounded-lg px-2.5 py-1 text-[11px] font-medium ${
                        mingMode === 'freeform'
                          ? 'bg-[#81ff07] font-semibold text-black'
                          : 'border border-white/[0.16] bg-white/[0.05] text-[#c4c4c4]'
                      }`}
                    >
                      导演自由表达
                    </button>
                  </div>
                </div>
                <p className="text-[11px] leading-relaxed text-[#c4c4c4]/90">
                  {mingMode === 'freeform'
                    ? '当前已启用「导演自由表达」：可在试听台词中自然融入呼吸、轻笑、停顿等副语言演绎，系统将自动屏蔽音色属性与性别标签以避免模式冲突。'
                    : '当前已启用「音色属性定制」：按音色特征描述生成专属音色，不可与「导演自由表达」副语言模式混传。'}
                </p>
              </div>
            )}
          </div>

          <div className="space-y-2">
            <div className="text-xs font-medium text-[#c4c4c4]">企业常用音色灵感胶囊（点击一键填入）</div>
            <div className="flex flex-wrap gap-2">
              {ENTERPRISE_PROMPT_CAPSULES.map((cap) => (
                <button
                  key={cap.title}
                  type="button"
                  onClick={() => {
                    setVoicePrompt(cap.prompt)
                    setPreviewText(cap.preview)
                    setDesignGender(cap.gender)
                    setDesignVoiceName(cap.title)
                  }}
                  className="rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-1.5 text-xs text-[#c4c4c4] hover:brightness-105/20"
                >
                  {cap.title}
                </button>
              ))}
            </div>
          </div>

          <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
            <Field className="flex flex-col gap-1 md:col-span-2">
              <FieldLabel className="text-[#c4c4c4]">音色特征描述</FieldLabel>
              <textarea
                aria-label="音色特征描述"
                rows={3}
                value={voicePrompt}
                onChange={(e) => setVoicePrompt(e.target.value)}
                className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <div className="flex flex-col justify-between gap-2">
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">专属音色命名</FieldLabel>
                <input
                  aria-label="专属音色命名"
                  value={designVoiceName}
                  onChange={(e) => setDesignVoiceName(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
              </Field>

              <div className="grid grid-cols-2 gap-2">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">音色性别</FieldLabel>
                  <select
                    aria-label="音色性别"
                    value={designGender}
                    onChange={(e) => setDesignGender(e.target.value as 'female' | 'male' | 'neutral')}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white"
                  >
                    <option value="female">女声</option>
                    <option value="male">男声</option>
                    <option value="neutral">中性</option>
                  </select>
                </Field>

                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">目标语种</FieldLabel>
                  <select
                    aria-label="目标语种"
                    value={designLang}
                    onChange={(e) => setDesignLang(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white"
                  >
                    <option value="zh-CN">中文普通话</option>
                    <option value="en-US">英文</option>
                  </select>
                </Field>
              </div>
            </div>

            <Field className="flex flex-col gap-1 md:col-span-3">
              <FieldLabel className="text-[#c4c4c4]">试听台词文本</FieldLabel>
              <div className="flex flex-wrap gap-2">
                <input
                  aria-label="试听台词文本"
                  value={previewText}
                  onChange={(e) => setPreviewText(e.target.value)}
                  className="h-10 min-w-0 flex-1 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
                <button
                  type="button"
                  disabled={designing}
                  onClick={() => void handleGenerateDesign()}
                  className="h-10 rounded-xl bg-[#81ff07] px-4 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                >
                  {designing ? '正在生成候选音色...' : '生成 3 组候选音色'}
                </button>
              </div>
            </Field>
          </div>

          {candidates.length > 0 && (
            <div className="space-y-2 border-t border-white/[0.09] pt-3">
              <div className="flex items-center justify-between">
                <h3 className="text-sm font-semibold text-white">候选音色试听对比</h3>
                <span className="text-[11px] text-[#9b9b9b]">试听片段均已嵌入合规盲水印，定稿后自动持久化</span>
              </div>
              <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
                {candidates.map((cand, idx) => {
                  const durSec = cand.duration_ms ? (cand.duration_ms / 1000).toFixed(1) : '2.0'
                  const snrText = typeof cand.snr_db === 'number' ? `${cand.snr_db.toFixed(1)} dB` : '优质'
                  const isPlaying = playingCandIdx === cand.index
                  const isCommitting = committingIdx === cand.index
                  return (
                    <div
                      key={cand.index}
                      className="flex flex-col justify-between gap-3 rounded-xl border border-white/[0.09] bg-white/[0.03] p-3"
                    >
                      <div className="space-y-1.5">
                        <div className="flex items-center justify-between">
                          <span className="text-sm font-semibold text-white">候选方案 {idx + 1}</span>
                          <span className="rounded-full bg-emerald-500/15 px-2 py-0.5 text-[10px] text-emerald-300">
                            盲水印已保护
                          </span>
                        </div>
                        <div className="flex items-center gap-3 text-[11px] text-[#9b9b9b] tabular-nums">
                          <span>时长 {durSec} 秒</span>
                          <span>信噪比 {snrText}</span>
                        </div>
                      </div>

                      <div className="flex flex-col gap-2">
                        <button
                          type="button"
                          onClick={() => void handlePlayCandidate(cand)}
                          className="w-full rounded-lg border border-sky-400/35 bg-[#81ff07]/10 py-1.5 text-xs font-medium text-[#c4c4c4] hover:brightness-105/20"
                        >
                          {isPlaying ? '停止播放' : '试听该候选音色'}
                        </button>
                        <button
                          type="button"
                          disabled={isCommitting}
                          onClick={() => void handleCommitCandidate(cand)}
                          className="w-full rounded-lg bg-emerald-600 py-1.5 text-xs font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                        >
                          {isCommitting ? '正在固化入库...' : '定稿并保存为专属音色'}
                        </button>
                      </div>
                    </div>
                  )
                })}
              </div>
            </div>
          )}
        </div>
      )}

      {activeTab === 'clone' && (
        <div className="grid grid-cols-1 gap-4 md:grid-cols-12">
          <div className="space-y-3 md:col-span-7">
            <div className="rounded-xl border border-[#81ff07]/40 bg-[#81ff07]/10 p-3">
              <div className="text-[#9b9b9b]">10 秒一次性随机活体口令（两分钟内有效）：</div>
              <div className="mt-1 text-sm font-semibold text-[#c4c4c4]">{cloneChallenge}</div>
            </div>

            <div className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
              <div className="flex items-center justify-between text-xs text-[#c4c4c4]">
                <span>实时麦克风电平与信噪比门禁（要求不低于 15.0 dB）</span>
                <span
                  className={`tabular-nums font-medium ${
                    cloneSnrDb >= 15 ? 'text-emerald-300' : cloneSnrDb > 0 ? 'text-amber-300' : 'text-[#9b9b9b]'
                  }`}
                >
                  {cloneSnrDb > 0 ? `${cloneSnrDb.toFixed(1)} dB` : '待采样'}
                </span>
              </div>
              <div className="mt-3 flex h-14 items-end gap-1.5">
                {cloneBars.map((h, i) => (
                  <span
                    key={i}
                    style={{ height: `${cloneRecording ? h : 18}%` }}
                    className="flex-1 rounded-t bg-sky-400/70 transition-all"
                  />
                ))}
              </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={() => void toggleCloneSample()}
                className="rounded-xl bg-[#81ff07] px-4 py-2 font-medium text-black font-semibold hover:brightness-105"
              >
                {cloneRecording ? '结束采样并提交建档' : '开始 10 秒活体采样'}
              </button>
              <button
                type="button"
                onClick={replayClonePcm}
                className="rounded-xl border border-white/[0.16] bg-white/[0.05] px-4 py-2 text-white/85 hover:bg-white/[0.1]"
              >
                原声复听
              </button>
            </div>
          </div>

          <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.02] p-3 md:col-span-5">
            <h3 className="text-sm font-semibold text-white">真人声音授权与建档信息</h3>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">克隆音色名称</FieldLabel>
              <input
                aria-label="克隆音色名称"
                value={cloneName}
                onChange={(e) => setCloneName(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">书面授权文件哈希（可选，留空自动生成校验摘要）</FieldLabel>
              <input
                aria-label="书面授权文件哈希"
                value={cloneAuthHash}
                onChange={(e) => setCloneAuthHash(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <CheckboxField
              label="已签署书面声音授权声明并知悉声纹水印保护"
              checked={cloneAuthorized}
              onCheckedChange={setCloneAuthorized}
            />

            <div className="rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 py-2 text-[11px] text-[#9b9b9b]">
              当前组织已建档真人克隆音色：{clonedVoicesCount} 个。如无需克隆真人声线，可切换至「官方预置音色库」或「一句话音色设计」免录音立即启用。
            </div>
          </div>
        </div>
      )}
    </section>
  )
}
