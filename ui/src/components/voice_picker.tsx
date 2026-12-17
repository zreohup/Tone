import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { registerBizErrMap } from '../err/auth-err'
import { formatUserError } from '../err/biz-err'

registerBizErrMap({
  voice_engine_not_configured:
    '尚未配置可用的语音合成引擎，请先前往「模型与语音凭据金库」完成引擎地址与密钥配置后再试听或定制。',
})

const PRESET_DISPLAY_NAMES: Record<string, string> = {
  serena: '知性温婉女声',
  vivian: '明快干练女声',
  uncle_fu: '沉稳醇厚男声',
}

export function displayVoiceName(name: string, speakerRef?: string): string {
  const raw = (name ?? '').trim()
  const stripped = raw.replace(/^(?:Serena|Vivian|Uncle_Fu)\s*[·•\-—:]\s*/i, '').trim()
  if (stripped && stripped !== raw) return stripped
  const refKey = (speakerRef ?? raw).trim().toLowerCase()
  if (PRESET_DISPLAY_NAMES[refKey] && (!raw || /^(?:Serena|Vivian|Uncle_Fu)$/i.test(raw))) {
    return PRESET_DISPLAY_NAMES[refKey]
  }
  return raw || PRESET_DISPLAY_NAMES[refKey] || '标准预置音色'
}

export function isVoiceEngineUnconfigured(err: unknown): boolean {
  if (!err || typeof err !== 'object') return false
  return (err as { code?: unknown }).code === 'voice_engine_not_configured'
}
import { apiFetch, fetchBlobWithPoP } from '../lib/bridge'
import { useAppStore } from '../lib/store'
import type { VoiceItem } from '../lib/types'

export interface VoiceItemExt extends Partial<VoiceItem> {
  id: string
  name: string
  status?: VoiceItem['status']
  enabled?: boolean
  source_kind?: string
  sourceKind?: string
  engine_kind?: string
  engineKind?: string
  speaker_ref?: string
  speakerRef?: string
  target_model?: string
  targetModel?: string
  gender?: string
  lang?: string
  tags?: string[]
  fallback_id?: string
  fallbackId?: string
  ref_wav_path?: string
  refWavPath?: string
  has_local_anchor?: boolean
  preview_text?: string
  previewText?: string
}

export interface CatalogVoiceItem {
  catalog_key: string
  engine_kind: string
  speaker_ref: string
  name: string
  gender?: string
  lang?: string
  tags?: string[]
  sample_text?: string
  target_model?: string
  engine_ready?: boolean
  adopted_voice_id?: string
}

export interface VoicePickerProps {
  value: string
  onChange: (voiceId: string) => void
  voices?: VoiceItemExt[]
  onVoicesChanged?: (voices: VoiceItemExt[]) => void
  label?: string
  emptyLabel?: string
  allowQuickAdopt?: boolean
  previewText?: string
  compact?: boolean
  className?: string
  onOpenVault?: () => void
}

const DEFAULT_PREVIEW_TEXT = '您好，这里是机构智能语音坐席，很高兴为您服务。'

export function normalizeSourceKind(v: VoiceItemExt): 'preset' | 'designed' | 'cloned' {
  const raw = (v.source_kind ?? v.sourceKind ?? '').toLowerCase()
  if (raw === 'preset') return 'preset'
  if (raw === 'designed') return 'designed'
  return 'cloned'
}

export function normalizeEngineKind(v: VoiceItemExt): string {
  return (v.engine_kind ?? v.engineKind ?? 'local_cosy').toLowerCase()
}

export function sourceKindLabel(kind: string): string {
  switch (kind.toLowerCase()) {
    case 'preset':
      return '预置'
    case 'designed':
      return '一句话定制'
    case 'cloned':
      return '真人克隆'
    default:
      return '标准音色'
  }
}

export function sourceBadgeClass(kind: string): string {
  switch (kind.toLowerCase()) {
    case 'preset':
      return 'border-emerald-400/35 bg-emerald-500/15 text-emerald-200'
    case 'designed':
      return 'border-violet-400/35 bg-violet-500/15 text-violet-200'
    case 'cloned':
      return 'border-sky-400/35 bg-[#81ff07]/10 text-[#c4c4c4]'
    default:
      return 'border-white/[0.16] bg-white/10 text-black font-semibold/85'
  }
}

export function engineKindLabel(engine: string): string {
  switch (engine.toLowerCase()) {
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
    case 'moss_cloud':
      return 'MOSS 实时语音'
    case 'doubao_cloud':
      return '豆包云端语音'
    case 'bailian_cloud':
      return '百炼云端语音'
    default:
      return '本地合成'
  }
}

export function isCloudEngine(engine: string): boolean {
  const e = engine.toLowerCase()
  return e === 'moss_cloud' || e === 'doubao_cloud' || e === 'bailian_cloud' || e === 'minimax_cloud'
}

export function genderLabel(gender?: string): string {
  switch ((gender ?? '').toLowerCase()) {
    case 'female':
      return '女声'
    case 'male':
      return '男声'
    case 'neutral':
      return '中性'
    default:
      return '标准'
  }
}

export function isVoiceEnabled(v: VoiceItemExt): boolean {
  if (v.status === 'revoked') return false
  if (v.enabled === false) return false
  return true
}

export function VoicePicker({
  value,
  onChange,
  voices: externalVoices,
  onVoicesChanged,
  label = '绑定合成音色',
  emptyLabel = '使用默认标准音色',
  allowQuickAdopt = true,
  previewText = DEFAULT_PREVIEW_TEXT,
  compact = false,
  className = '',
  onOpenVault,
}: VoicePickerProps) {
  const { notify, navigate } = useAppStore()
  const [internalVoices, setInternalVoices] = useState<VoiceItemExt[]>(externalVoices ?? [])
  const [loadingVoices, setLoadingVoices] = useState(false)
  const [drawerOpen, setDrawerOpen] = useState(false)
  const [catalog, setCatalog] = useState<CatalogVoiceItem[]>([])
  const [loadingCatalog, setLoadingCatalog] = useState(false)
  const [catalogError, setCatalogError] = useState('')
  const [adoptingKey, setAdoptingKey] = useState('')
  const [previewKey, setPreviewKey] = useState('')
  const [previewErr, setPreviewErr] = useState('')
  const [previewNeedsVault, setPreviewNeedsVault] = useState(false)

  const audioRef = useRef<HTMLAudioElement | null>(null)
  const objectUrlRef = useRef<string>('')
  const mountedRef = useRef(true)

  const stopAudio = useCallback(() => {
    if (audioRef.current) {
      audioRef.current.onended = null
      audioRef.current.onerror = null
      audioRef.current.pause()
      audioRef.current = null
    }
    if (objectUrlRef.current) {
      URL.revokeObjectURL(objectUrlRef.current)
      objectUrlRef.current = ''
    }
    setPreviewKey('')
  }, [])

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      stopAudio()
    }
  }, [stopAudio])

  useEffect(() => {
    if (externalVoices) {
      setInternalVoices(externalVoices)
    }
  }, [externalVoices])

  const fetchVoices = useCallback(async () => {
    setLoadingVoices(true)
    try {
      const res = await apiFetch<{ voices?: VoiceItemExt[]; items?: VoiceItemExt[] }>(
        'GET',
        '/api/v1/voices',
        undefined,
        true,
      )
      if (!mountedRef.current) return
      const list = (res.voices ?? res.items ?? []).filter(isVoiceEnabled)
      setInternalVoices(list)
      onVoicesChanged?.(list)
    } catch {
      // keep existing list if refresh fails
    } finally {
      if (mountedRef.current) setLoadingVoices(false)
    }
  }, [onVoicesChanged])

  useEffect(() => {
    if (externalVoices === undefined) {
      void fetchVoices()
    }
  }, [externalVoices, fetchVoices])

  const enabledVoices = useMemo(
    () => internalVoices.filter(isVoiceEnabled),
    [internalVoices],
  )

  const selectedVoice = useMemo(
    () => enabledVoices.find((v) => v.id === value) ?? null,
    [enabledVoices, value],
  )

  const playBlobAudio = useCallback(
    async (key: string, blob: Blob) => {
      stopAudio()
      if (!mountedRef.current) return
      const url = URL.createObjectURL(blob)
      objectUrlRef.current = url
      const audio = new Audio(url)
      audioRef.current = audio
      setPreviewKey(key)
      audio.onended = () => {
        if (mountedRef.current) stopAudio()
      }
      audio.onerror = () => {
        if (mountedRef.current) {
          stopAudio()
          setPreviewErr('浏览器未能播放试听音频，请检查扬声器设置')
        }
      }
      await audio.play()
    },
    [stopAudio],
  )

  const handlePreviewSelected = async () => {
    if (!value) {
      notify('请先选择具体音色', '选中任一可用音色后即可在线试听带水印示例音频', 'info')
      return
    }
    const key = `voice:${value}`
    if (previewKey === key) {
      stopAudio()
      return
    }
    setPreviewErr('')
    setPreviewKey(`loading:${key}`)
    try {
      const text = selectedVoice?.preview_text || selectedVoice?.previewText || previewText
      const { blob } = await fetchBlobWithPoP(
        'POST',
        `/api/v1/voices/${encodeURIComponent(value)}/preview`,
        { text },
      )
      await playBlobAudio(key, blob)
    } catch (err) {
      if (mountedRef.current) {
        stopAudio()
        const msg = formatUserError(err, '音色试听失败，请确认语音合成引擎已就绪')
        setPreviewErr(msg)
        notify('音色试听失败', msg, 'error')
      }
    }
  }

  const loadCatalog = useCallback(async () => {
    setLoadingCatalog(true)
    setCatalogError('')
    try {
      const res = await apiFetch<{
        items?: CatalogVoiceItem[]
        voices?: CatalogVoiceItem[]
        catalog?: CatalogVoiceItem[]
      }>('GET', '/api/v1/voices/catalog?engine=all', undefined, true)
      if (!mountedRef.current) return
      const list = res.items ?? res.voices ?? res.catalog ?? []
      setCatalog(list)
    } catch (err) {
      if (mountedRef.current) {
        setCatalogError(formatUserError(err, '无法加载官方预置音色目录，请稍后重试'))
      }
    } finally {
      if (mountedRef.current) setLoadingCatalog(false)
    }
  }, [])

  const toggleDrawer = () => {
    const next = !drawerOpen
    setDrawerOpen(next)
    if (next && catalog.length === 0) {
      void loadCatalog()
    }
  }

  const handlePreviewCatalog = async (item: CatalogVoiceItem) => {
    const key = `cat:${item.catalog_key}`
    if (previewKey === key) {
      stopAudio()
      return
    }
    setPreviewErr('')
    setPreviewNeedsVault(false)
    setPreviewKey(`loading:${key}`)
    try {
      const { blob } = await fetchBlobWithPoP('POST', '/api/v1/voices/catalog/preview', {
        engine_kind: item.engine_kind,
        speaker_ref: item.speaker_ref,
        text: item.sample_text || previewText,
      })
      await playBlobAudio(key, blob)
    } catch (err) {
      if (mountedRef.current) {
        stopAudio()
        const msg = formatUserError(err, '预置音色试听失败，请稍后重试')
        setPreviewErr(msg)
        setPreviewNeedsVault(isVoiceEngineUnconfigured(err) || item.engine_ready === false)
        notify('试听失败', msg, 'error')
      }
    }
  }

  const handleAdoptPreset = async (item: CatalogVoiceItem) => {
    const labelName = displayVoiceName(item.name, item.speaker_ref)
    if (item.adopted_voice_id) {
      onChange(item.adopted_voice_id)
      setDrawerOpen(false)
      notify('已切换为该预置音色', `${labelName} 已绑定至当前表单`, 'success')
      return
    }
    setAdoptingKey(item.catalog_key)
    setCatalogError('')
    try {
      const res = await apiFetch<{
        id?: string
        voice?: VoiceItemExt
      }>(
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
          preview_text: item.sample_text ?? previewText,
        },
        true,
      )
      const adoptedId = res.id ?? res.voice?.id ?? ''
      setCatalog((prev) =>
        prev.map((c) =>
          c.catalog_key === item.catalog_key
            ? { ...c, adopted_voice_id: adoptedId || c.adopted_voice_id }
            : c,
        ),
      )
      await fetchVoices()
      if (adoptedId) {
        onChange(adoptedId)
      }
      notify('官方预置音色已选用', `${labelName} 已加入本组织音色库并自动选中`, 'success')
      setDrawerOpen(false)
    } catch (err) {
      if (mountedRef.current) {
        const msg = formatUserError(err, '选用预置音色失败，请稍后重试')
        setCatalogError(msg)
        notify('选用失败', msg, 'error')
      }
    } finally {
      if (mountedRef.current) setAdoptingKey('')
    }
  }

  const selectedSource = selectedVoice ? normalizeSourceKind(selectedVoice) : ''
  const selectedEngine = selectedVoice ? normalizeEngineKind(selectedVoice) : ''
  const selectedIsCloud = selectedVoice ? isCloudEngine(selectedEngine) : false
  const selectedFallbackId = selectedVoice ? (selectedVoice.fallback_id ?? selectedVoice.fallbackId ?? '') : ''
  const selectedRefWav = selectedVoice
    ? Boolean(selectedVoice.has_local_anchor || selectedVoice.ref_wav_path || selectedVoice.refWavPath)
    : false
  const fallbackVoiceName = useMemo(() => {
    if (!selectedFallbackId) return ''
    return enabledVoices.find((v) => v.id === selectedFallbackId)?.name ?? ''
  }, [enabledVoices, selectedFallbackId])

  const selectedPreviewActive = previewKey === `voice:${value}`
  const selectedPreviewLoading = previewKey === `loading:voice:${value}`

  return (
    <div className={`space-y-2 ${className}`}>
      <Field className="flex flex-col gap-1.5">
        <div className="flex items-center justify-between gap-2">
          <FieldLabel className="text-[#c4c4c4]">{label}</FieldLabel>
          {allowQuickAdopt && (
            <button
              type="button"
              onClick={toggleDrawer}
              className="text-[11px] font-medium text-[#81ff07] hover:text-[#c4c4c4]"
            >
              {drawerOpen ? '收起官方预置库' : '从官方预置库快速选用'}
            </button>
          )}
        </div>
        <div className="flex items-center gap-2">
          <select
            aria-label={label}
            value={value}
            disabled={loadingVoices}
            onChange={(e) => {
              stopAudio()
              setPreviewErr('')
              onChange(e.target.value)
            }}
            className="h-10 flex-1 rounded-xl border border-white/[0.09] bg-[#0a0a0a] px-3 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
          >
            <option value="">{emptyLabel}</option>
            {enabledVoices.map((v) => {
              const sk = sourceKindLabel(normalizeSourceKind(v))
              const ek = engineKindLabel(normalizeEngineKind(v))
              return (
                <option key={v.id} value={v.id}>
                  {`${v.name} · ${sk} · ${ek}`}
                </option>
              )
            })}
          </select>
          <button
            type="button"
            disabled={!value || selectedPreviewLoading}
            onClick={() => void handlePreviewSelected()}
            className={`h-10 shrink-0 rounded-xl border px-3 text-xs font-medium transition disabled:opacity-45 ${
              selectedPreviewActive
                ? 'border-amber-400/50 bg-amber-500/20 text-amber-100'
                : 'border-sky-400/35 bg-[#81ff07]/10 text-black font-semibold hover:brightness-105/25'
            }`}
          >
            {selectedPreviewLoading ? '合成中...' : selectedPreviewActive ? '停止试听' : '试听'}
          </button>
        </div>
      </Field>

      {selectedVoice && (
        <div className="flex flex-wrap items-center gap-1.5 text-[11px]">
          <span className={`rounded-full border px-2 py-0.5 font-medium ${sourceBadgeClass(selectedSource)}`}>
            {sourceKindLabel(selectedSource)}
          </span>
          <span className="rounded-full border border-white/[0.16] bg-white/[0.06] px-2 py-0.5 text-white/85">
            {engineKindLabel(selectedEngine)}
          </span>
          {selectedVoice.gender && (
            <span className="rounded-full border border-white/[0.09] bg-white/[0.04] px-2 py-0.5 text-[#c4c4c4]">
              {genderLabel(selectedVoice.gender)}
            </span>
          )}
          {selectedIsCloud && (
            <span
              className={`rounded-full border px-2 py-0.5 ${
                selectedFallbackId || selectedRefWav
                  ? 'border-teal-400/35 bg-teal-500/15 text-teal-200'
                  : 'border-amber-400/35 bg-amber-500/15 text-amber-200'
              }`}
            >
              {selectedFallbackId
                ? `降级护航：${fallbackVoiceName || '已绑定本地备份音色'}`
                : selectedRefWav
                  ? '已备本地断网兜底'
                  : '降级护航：云端异常自动切本地同性别音色'}
            </span>
          )}
        </div>
      )}

      {previewErr && (
        <div
          role="alert"
          className="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-200"
        >
          <span>{previewErr}</span>
          {previewNeedsVault && (
            <button
              type="button"
              onClick={() => (onOpenVault ? onOpenVault() : navigate('/admin/speech'))}
              className="shrink-0 rounded-md border border-amber-300/40 bg-amber-400/15 px-2 py-0.5 text-[11px] font-medium text-amber-100 hover:bg-amber-400/25"
            >
              前往配置模型与语音引擎
            </button>
          )}
        </div>
      )}

      {allowQuickAdopt && drawerOpen && (
        <div className="space-y-2.5 rounded-xl border border-[#81ff07]/40 bg-[#0a0a0a]/85 p-3">
          <div className="flex items-center justify-between gap-2">
            <div>
              <div className="text-xs font-semibold text-white">官方预置音色快速选用</div>
              <div className="text-[11px] text-[#9b9b9b]">
                免录音免审批，试听满意后一键加入本组织并自动绑定
              </div>
            </div>
            <button
              type="button"
              onClick={() => void loadCatalog()}
              disabled={loadingCatalog}
              className="rounded-lg border border-white/[0.16] bg-white/[0.05] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.1] disabled:opacity-50"
            >
              {loadingCatalog ? '刷新中...' : '刷新目录'}
            </button>
          </div>

          {catalogError && (
            <div role="alert" className="rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-200">
              {catalogError}
            </div>
          )}

          {loadingCatalog && catalog.length === 0 ? (
            <div className="py-4 text-center text-[11px] text-[#9b9b9b]">正在加载官方预置音色目录...</div>
          ) : catalog.length === 0 ? (
            <div className="rounded-lg border border-white/[0.09] bg-white/[0.02] p-3 text-[11px] text-[#9b9b9b]">
              暂无可用的官方预置音色条目
            </div>
          ) : (
            <div className={`grid gap-2 ${compact ? 'grid-cols-1' : 'grid-cols-2'} max-h-64 overflow-y-auto pr-1`}>
              {catalog.map((item) => {
                const isPlaying = previewKey === `cat:${item.catalog_key}`
                const isLoading = previewKey === `loading:cat:${item.catalog_key}`
                const isAdopting = adoptingKey === item.catalog_key
                const adopted = Boolean(item.adopted_voice_id)
                return (
                  <div
                    key={item.catalog_key}
                    className="flex flex-col justify-between gap-2 rounded-lg border border-white/[0.09] bg-white/[0.03] p-2.5"
                  >
                    <div className="space-y-1">
                      <div className="flex items-center justify-between gap-2">
                        <span className="truncate text-xs font-medium text-white">
                          {displayVoiceName(item.name, item.speaker_ref)}
                        </span>
                        <span
                          className={`shrink-0 rounded-full px-1.5 py-0.5 text-[10px] ${
                            item.engine_ready === false
                              ? 'bg-amber-500/15 text-amber-200'
                              : 'bg-emerald-500/15 text-emerald-200'
                          }`}
                        >
                          {item.engine_ready === false ? '需先配置引擎' : '引擎就绪'}
                        </span>
                      </div>
                      <div className="flex flex-wrap items-center gap-1 text-[10px] text-[#c4c4c4]">
                        <span className="rounded bg-white/10 px-1.5 py-0.5">
                          {engineKindLabel(item.engine_kind)}
                        </span>
                        <span className="rounded bg-white/[0.06] px-1.5 py-0.5">
                          {genderLabel(item.gender)}
                        </span>
                        {(item.tags ?? []).slice(0, 2).map((tag) => (
                          <span key={tag} className="rounded bg-[#81ff07]/10 px-1.5 py-0.5 text-[#c4c4c4]">
                            {tag}
                          </span>
                        ))}
                      </div>
                    </div>

                    <div className="flex items-center justify-end gap-1.5">
                      <button
                        type="button"
                        disabled={isLoading}
                        onClick={() => void handlePreviewCatalog(item)}
                        className="rounded-md border border-white/[0.16] bg-white/[0.06] px-2 py-1 text-[11px] text-white hover:bg-white/[0.12] disabled:opacity-50"
                      >
                        {isLoading ? '合成中...' : isPlaying ? '停止' : '试听'}
                      </button>
                      <button
                        type="button"
                        disabled={isAdopting}
                        onClick={() => void handleAdoptPreset(item)}
                        className={`rounded-md px-2.5 py-1 text-[11px] font-medium text-white disabled:opacity-50 ${
                          adopted ? 'bg-emerald-700 hover:bg-emerald-600' : 'bg-[#81ff07] hover:brightness-105'
                        }`}
                      >
                        {isAdopting ? '选用中...' : adopted ? '已选用·绑定' : '选用并绑定'}
                      </button>
                    </div>
                  </div>
                )
              })}
            </div>
          )}
        </div>
      )}
    </div>
  )
}
