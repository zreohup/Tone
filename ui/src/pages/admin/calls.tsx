import { Field, FieldLabel } from '@ui-sdk/react/field'
import { type ChangeEvent, useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { SliderField } from '../../components/controls-gate'
import { CustomerTagBadges, CustomerTagsDrawer, LiveWall } from '../../components/live-wall'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { formatUserError } from '../../err/biz-err'
import type { TrackSoloMode } from '../../lib/audio-player'
import { apiFetch, downloadWithPoP } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import { listTags, previewTagEntries } from '../../lib/tags-api'
import type {
  AuditItem,
  BatchAbortResponse,
  BatchCreateInput,
  BatchCreateResponse,
  CallItem,
  RouteItem,
  SchemaFieldSpec,
  TagDefItem,
} from '../../lib/types'

interface CallStatsSummary {
  total_calls?: number
  total?: number
  inbound_calls?: number
  inbound?: number
  outbound_calls?: number
  outbound?: number
  answered_calls?: number
  answered?: number
  answer_rate?: number
  avg_duration_sec?: number
  ai_auto_rate?: number
  takeover_rate?: number
  guard_rate?: number
  guard_intercept_rate?: number
  record_count?: number
  record_cnt?: number
  open_brief_count?: number
  open_brief_cnt?: number
  sched_brief_count?: number
  total_cost_micros?: number
  cost_micros?: number
}

type CallWithMeta = CallItem & {
  engine_mode?: string
  voice_mode?: string
  speech_mode?: string
  engineMode?: string
  voiceMode?: string
  cost_micros?: number
  costMicros?: number
  candidate_tags?: string[]
}

function formatRmbFromMicros(micros?: number): string {
  const safe = typeof micros === 'number' && Number.isFinite(micros) ? micros : 0
  return `¥${(safe / 1_000_000).toLocaleString('zh-CN', {
    minimumFractionDigits: 2,
    maximumFractionDigits: 2,
  })}`
}

function resolveCallChainBadge(call: CallItem | null | undefined): { label: string; className: string } | null {
  if (!call) return null
  const ext = call as CallWithMeta
  const raw = ext.engine_mode || ext.voice_mode || ext.speech_mode || ext.engineMode || ext.voiceMode || ''
  switch (raw) {
    case 'local_omni_native':
      return {
        label: '全模态直通',
        className: 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200',
      }
    case 'local_omni_hybrid':
      return {
        label: '音色联动',
        className: 'border-[#81ff07]/40 bg-[#81ff07]/10 text-[#c4c4c4]',
      }
    case 'local_cascade':
      return {
        label: '级联保底',
        className: 'border-amber-400/40 bg-amber-500/15 text-amber-200',
      }
    case 'cloud_realtime':
      return {
        label: '云端实时',
        className: 'border-indigo-400/40 bg-indigo-500/15 text-indigo-200',
      }
    default:
      return null
  }
}

interface BatchRecord {
  id: string
  name: string
  status?: string
  route_id?: string
  callback_reason?: string
  total_count?: number
  queued_count?: number
  dialing_count?: number
  answered_count?: number
  failed_count?: number
  unanswered_count?: number
  canceled_count?: number
  record_count?: number
  skipped_opt_out?: number
  total?: number
  queued?: number
  dialing?: number
  done?: number
  connected?: number
  failed?: number
  canceled?: number
  confirmed?: number
}

interface EntryRow {
  id: string
  name: string
  phone: string
  tags?: string[] | string | null
  note?: string
  attrs?: Record<string, unknown> | null
  opt_out?: boolean
  created_at?: string
}

export function normalizeTags(raw: unknown): string[] {
  if (Array.isArray(raw)) {
    return raw.map((item) => String(item ?? '').trim()).filter(Boolean)
  }
  if (typeof raw === 'string') {
    return raw
      .split(/[,，;\n]+/)
      .map((item) => item.trim())
      .filter(Boolean)
  }
  return []
}

export function parseSchemaSpecFields(spec: unknown): SchemaFieldSpec[] {
  let raw = spec
  if (typeof raw === 'string') {
    try {
      raw = JSON.parse(raw) as unknown
    } catch {
      return []
    }
  }
  const list = Array.isArray(raw)
    ? raw
    : raw && typeof raw === 'object' && Array.isArray((raw as { fields?: unknown }).fields)
      ? (raw as { fields: unknown[] }).fields
      : []
  const out: SchemaFieldSpec[] = []
  for (const entry of list) {
    if (!entry || typeof entry !== 'object') continue
    const rec = entry as Record<string, unknown>
    const key = String(rec.key ?? '').trim()
    const label = String(rec.label ?? key).trim()
    if (!key) continue
    const dt = String(rec.dataType ?? rec.data_type ?? 'text')
    const dataType: SchemaFieldSpec['dataType'] =
      dt === 'number' || dt === 'enum' || dt === 'datetime' ? dt : 'text'
    out.push({
      key,
      label,
      dataType,
      required: rec.required !== undefined ? Boolean(rec.required) : true,
      needEvidence:
        rec.needEvidence !== undefined
          ? Boolean(rec.needEvidence)
          : rec.need_evidence !== undefined
            ? Boolean(rec.need_evidence)
            : true,
    })
  }
  return out
}

interface RecordLedgerRow {
  id: string
  call_id: string
  entry_id?: string
  customer_name?: string
  entry_name?: string
  phone?: string
  schema_id?: string
  status: string
  intent: string
  data?: Record<string, unknown>
  created_at?: string
}

interface BriefNoteItem {
  at?: string
  actor?: string
  note?: string
  outcome_tag?: string
}

interface BriefTimelineRow {
  id: string
  call_id?: string
  entry_id?: string
  customer_name?: string
  entry_name?: string
  title?: string
  phone?: string
  status?: string
  outcome_tag?: string
  latest_note?: string
  remind_at?: string
  auto_callback?: boolean
  notes_log?: BriefNoteItem[]
}

function isTempCustomerName(name?: string): boolean {
  const s = (name ?? '').trim()
  if (!s) return true
  return s.startsWith('来电客户-') || s.startsWith('外呼客户-')
}

function normalizePhoneDigits(phone?: string): string {
  return (phone ?? '').replace(/\D+/g, '')
}

function resolveDisplayCustomer(opts: {
  name?: string
  entryName?: string
  entryId?: string
  phone?: string
  callId?: string
  entryById: Map<string, EntryRow>
  entryByPhone: Map<string, EntryRow>
  callById: Map<string, CallItem>
}): { primary: string; phone: string } {
  const call = opts.callId ? opts.callById.get(opts.callId) : undefined
  const entryFromId = opts.entryId
    ? opts.entryById.get(opts.entryId)
    : call?.entryId || call?.entry_id
      ? opts.entryById.get(call.entryId || call.entry_id || '')
      : undefined
  const callPhone = call ? (call.direction === 'inbound' ? call.caller : call.callee) : ''
  const phone = (opts.phone || entryFromId?.phone || callPhone || '').trim()
  const entryFromPhone = phone ? opts.entryByPhone.get(normalizePhoneDigits(phone)) : undefined

  const candidates = [
    opts.name,
    opts.entryName,
    entryFromId?.name,
    call?.customerName,
    call?.customer_name,
    call?.entryName,
    call?.entry_name,
    entryFromPhone?.name,
  ]
  for (const cand of candidates) {
    if (cand && !isTempCustomerName(cand)) {
      return { primary: cand.trim(), phone }
    }
  }
  return { primary: phone || '未登记号码', phone }
}

function intentLabel(intent?: string): string {
  switch (intent) {
    case 'high':
      return '高意向'
    case 'medium':
      return '常规跟进'
    case 'low':
      return '暂缓观察'
    case 'rejected':
      return '明确拒绝'
    default:
      return intent || '—'
  }
}

function briefStatusLabel(status?: string): string {
  switch (status) {
    case 'scheduled':
      return '已预约回访'
    case 'in_progress':
      return '跟进中'
    case 'resolved':
      return '已办结'
    default:
      return '待跟进'
  }
}

export function CallsPage() {
  const { player, openModal, notify } = useAppStore()
  const [stats, setStats] = useState<CallStatsSummary | null>(null)
  const [batches, setBatches] = useState<BatchRecord[]>([])
  const [routes, setRoutes] = useState<RouteItem[]>([])
  const [entries, setEntries] = useState<EntryRow[]>([])
  const [calls, setCalls] = useState<CallItem[]>([])
  const [recordsList, setRecordsList] = useState<RecordLedgerRow[]>([])
  const [briefsList, setBriefsList] = useState<BriefTimelineRow[]>([])
  const [audits, setAudits] = useState<AuditItem[]>([])
  const [schemaFieldLabels, setSchemaFieldLabels] = useState<Record<string, string>>({})

  const [selectedCallId, setSelectedCallId] = useState('')
  const [viewMode, setViewMode] = useState<'qa' | 'records' | 'briefs' | 'entries' | 'audits'>('qa')
  const [query, setQuery] = useState('')
  const [solo, setSolo] = useState<TrackSoloMode>('both')
  const [posMs, setPosMs] = useState(0)
  const [playing, setPlaying] = useState(false)
  const [sealReport, setSealReport] = useState<string>('录音防篡改存证校验就绪')
  const [loadError, setLoadError] = useState('')

  // Real batch builder inputs
  const [batchName, setBatchName] = useState('')
  const [batchRouteId, setBatchRouteId] = useState('')
  const [batchSource, setBatchSource] = useState<'manual' | 'entries' | 'briefs' | 'tags'>('manual')
  const [batchNumbers, setBatchNumbers] = useState('')
  const [batchEntryTag, setBatchEntryTag] = useState('')
  const [batchBriefIds, setBatchBriefIds] = useState<string[]>([])
  const [batchIncludeTags, setBatchIncludeTags] = useState<string[]>([])
  const [batchExcludeTags, setBatchExcludeTags] = useState<string[]>([])
  const [tagDefs, setTagDefs] = useState<TagDefItem[]>([])
  const [tagPreviewCount, setTagPreviewCount] = useState<number | null>(null)
  const [tagPreviewLoading, setTagPreviewLoading] = useState(false)
  const [tagPreviewError, setTagPreviewError] = useState('')
  const [batchReason, setBatchReason] = useState('')
  const [tagDrawerTarget, setTagDrawerTarget] = useState<{
    entryId: string
    customerName?: string
    phone?: string
  } | null>(null)

  // Customer entries CRUD + CSV import inputs
  const [editingEntryId, setEditingEntryId] = useState('')
  const [entryName, setEntryName] = useState('')
  const [entryPhone, setEntryPhone] = useState('')
  const [entryTags, setEntryTags] = useState('')
  const [entryNote, setEntryNote] = useState('')
  const [entryOptOut, setEntryOptOut] = useState(false)
  const [csvImportText, setCsvImportText] = useState('')

  // Multi-round followup inputs
  const [selectedBriefId, setSelectedBriefId] = useState('')
  const [followupNote, setFollowupNote] = useState('')
  const [followupOutcome, setFollowupOutcome] = useState('high')
  const [followupRemindAt, setFollowupRemindAt] = useState('')
  const [followupAutoCb, setFollowupAutoCb] = useState(false)

  const canvasRef = useRef<HTMLCanvasElement | null>(null)
  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  useEffect(() => {
    player.setOnTick((ms) => setPosMs(ms))
    return () => player.setOnTick(undefined)
  }, [player])

  const loadAll = useCallback(async () => {
    if (!mountedRef.current) return
    setLoadError('')
    try {
      const [statRes, batRes, rtRes, entRes, callRes, recRes, brfRes, audRes, schRes, tagRes] = await Promise.allSettled([
        apiFetch<CallStatsSummary>('GET', '/api/v1/calls/stats?days=7', undefined, true),
        apiFetch<{ items?: BatchRecord[]; batches?: BatchRecord[] }>('GET', '/api/v1/batches', undefined, true),
        apiFetch<{ items?: RouteItem[]; routes?: RouteItem[] }>('GET', '/api/v1/routes', undefined, true),
        apiFetch<{ items?: EntryRow[]; entries?: EntryRow[] }>('GET', '/api/v1/entries', undefined, true),
        apiFetch<{ items?: CallItem[]; calls?: CallItem[] }>('GET', '/api/v1/calls', undefined, true),
        apiFetch<{ items?: RecordLedgerRow[]; records?: RecordLedgerRow[] }>('GET', '/api/v1/records', undefined, true),
        apiFetch<{ items?: BriefTimelineRow[]; briefs?: BriefTimelineRow[] }>('GET', '/api/v1/briefs', undefined, true),
        apiFetch<{ items?: AuditItem[]; audits?: AuditItem[] }>('GET', '/api/v1/audits', undefined, true),
        apiFetch<{ schemas?: Array<{ spec?: unknown }>; items?: Array<{ spec?: unknown }> }>(
          'GET',
          '/api/v1/schemas',
          undefined,
          true,
        ),
        listTags(),
      ])
      if (!mountedRef.current) return

      if (statRes.status === 'fulfilled') setStats(statRes.value)
      if (batRes.status === 'fulfilled') setBatches(batRes.value.batches ?? batRes.value.items ?? [])
      if (rtRes.status === 'fulfilled') {
        const list = rtRes.value.routes ?? rtRes.value.items ?? []
        setRoutes(list)
        if (list.length > 0) setBatchRouteId((prev) => prev || list[0].id)
      }
      if (entRes.status === 'fulfilled') {
        const rawEntries = entRes.value.entries ?? entRes.value.items ?? []
        setEntries(rawEntries.map((e) => ({ ...e, tags: normalizeTags(e.tags) })))
      }
      if (callRes.status === 'fulfilled') {
        const list = callRes.value.calls ?? callRes.value.items ?? []
        setCalls(list)
        if (list.length > 0) setSelectedCallId((prev) => prev || list[0].id)
      } else {
        setLoadError(formatUserError(callRes.reason, '话单列表加载失败，请稍后重试'))
      }
      if (recRes.status === 'fulfilled') {
        setRecordsList(recRes.value.records ?? recRes.value.items ?? [])
      }
      if (brfRes.status === 'fulfilled') {
        const bList = brfRes.value.briefs ?? brfRes.value.items ?? []
        setBriefsList(bList)
        if (bList.length > 0) setSelectedBriefId((prev) => prev || bList[0].id)
      }
      if (audRes.status === 'fulfilled') {
        setAudits(audRes.value.audits ?? audRes.value.items ?? [])
      }
      if (schRes.status === 'fulfilled') {
        const map: Record<string, string> = {}
        for (const item of schRes.value.schemas ?? schRes.value.items ?? []) {
          for (const f of parseSchemaSpecFields(item.spec)) {
            if (f.key && f.label) map[f.key] = f.label
          }
        }
        setSchemaFieldLabels(map)
      }
      if (tagRes.status === 'fulfilled') {
        setTagDefs(tagRes.value)
      }
    } catch (err) {
      if (mountedRef.current) {
        setLoadError(formatUserError(err, '加载外呼与质检数据失败，请稍后重试'))
      }
    }
  }, [])

  useEffect(() => {
    void loadAll()
  }, [loadAll])

  useEffect(() => {
    if (batchSource !== 'tags') return
    if (tagDefs.length === 0) {
      void listTags()
        .then((items) => {
          if (mountedRef.current) setTagDefs(items)
        })
        .catch(() => {})
    }
  }, [batchSource, tagDefs.length])

  useEffect(() => {
    if (batchSource !== 'tags') return
    if (batchIncludeTags.length === 0 && batchExcludeTags.length === 0) {
      setTagPreviewCount(null)
      setTagPreviewError('')
      setTagPreviewLoading(false)
      return
    }
    let cancelled = false
    setTagPreviewLoading(true)
    setTagPreviewError('')
    void previewTagEntries(batchIncludeTags, batchExcludeTags)
      .then((res) => {
        if (!cancelled && mountedRef.current) {
          setTagPreviewCount(res.total)
        }
      })
      .catch((err) => {
        if (!cancelled && mountedRef.current) {
          setTagPreviewCount(null)
          setTagPreviewError(formatUserError(err, '预览命中客户数失败，请稍后重试'))
        }
      })
      .finally(() => {
        if (!cancelled && mountedRef.current) {
          setTagPreviewLoading(false)
        }
      })
    return () => {
      cancelled = true
    }
  }, [batchSource, batchIncludeTags, batchExcludeTags])

  const entryById = useMemo(() => new Map(entries.map((e) => [e.id, e])), [entries])
  const entryByPhone = useMemo(() => {
    const map = new Map<string, EntryRow>()
    for (const e of entries) {
      const digits = normalizePhoneDigits(e.phone)
      if (digits) map.set(digits, e)
    }
    return map
  }, [entries])
  const callById = useMemo(() => new Map(calls.map((c) => [c.id, c])), [calls])

  const selectedCall = useMemo(
    () => calls.find((c) => c.id === selectedCallId) ?? calls[0] ?? null,
    [calls, selectedCallId],
  )

  const selectedCallChainBadge = useMemo(
    () => resolveCallChainBadge(selectedCall),
    [selectedCall],
  )

  const selectedCallCostMicros = useMemo(() => {
    if (!selectedCall) return undefined
    const ext = selectedCall as CallWithMeta
    if (typeof ext.cost_micros === 'number' && Number.isFinite(ext.cost_micros)) {
      return ext.cost_micros
    }
    if (typeof ext.costMicros === 'number' && Number.isFinite(ext.costMicros)) {
      return ext.costMicros
    }
    return undefined
  }, [selectedCall])

  const statsCostMicros = useMemo(() => {
    if (typeof stats?.total_cost_micros === 'number' && Number.isFinite(stats.total_cost_micros)) {
      return stats.total_cost_micros
    }
    if (typeof stats?.cost_micros === 'number' && Number.isFinite(stats.cost_micros)) {
      return stats.cost_micros
    }
    return undefined
  }, [stats])

  const selectedBrief = useMemo(
    () => briefsList.find((b) => b.id === selectedBriefId) ?? briefsList[0] ?? null,
    [briefsList, selectedBriefId],
  )

  const pendingBriefs = useMemo(
    () => briefsList.filter((b) => b.status !== 'resolved'),
    [briefsList],
  )

  const toggleBatchBriefId = (id: string) => {
    setBatchBriefIds((prev) => (prev.includes(id) ? prev.filter((item) => item !== id) : [...prev, id]))
  }

  const toggleBatchIncludeTag = (name: string) => {
    setBatchIncludeTags((prev) => (prev.includes(name) ? prev.filter((item) => item !== name) : [...prev, name]))
    setBatchExcludeTags((prev) => prev.filter((item) => item !== name))
  }

  const toggleBatchExcludeTag = (name: string) => {
    setBatchExcludeTags((prev) => (prev.includes(name) ? prev.filter((item) => item !== name) : [...prev, name]))
    setBatchIncludeTags((prev) => prev.filter((item) => item !== name))
  }

  const resolveCallEntry = useCallback(
    (call: CallItem | null): EntryRow | undefined => {
      if (!call) return undefined
      const directId = call.entryId || call.entry_id
      if (directId) {
        const hit = entryById.get(directId)
        if (hit) return hit
      }
      const phone = call.direction === 'inbound' ? call.caller : call.callee
      const digits = normalizePhoneDigits(phone)
      return digits ? entryByPhone.get(digits) : undefined
    },
    [entryById, entryByPhone],
  )

  const handleJumpToCall = useCallback(
    (callId: string, utteranceSeq?: number | null) => {
      setTagDrawerTarget(null)
      setSelectedCallId(callId)
      setViewMode('qa')
      const targetCall = callById.get(callId)
      if (targetCall) {
        const matchedUtt =
          typeof utteranceSeq === 'number'
            ? targetCall.utterances.find((u) => u.seq === utteranceSeq)
            : targetCall.utterances.find((u) => u.channel === 1)
        if (matchedUtt) {
          setPosMs(matchedUtt.startMs)
          setSolo('ch1')
          player.setSoloMode('ch1')
          player.jumpToRange(matchedUtt.startMs, matchedUtt.endMs)
          setPlaying(true)
          notify('已跳转关联通话原声', `第 ${matchedUtt.seq} 句客户原话`, 'info')
          return
        }
      }
      notify('已定位关联通话', `已切换至通话 ${callId} 的双轨质检视图`, 'info')
    },
    [callById, notify, player],
  )

  const durationMs = Math.max(1000, (selectedCall?.durationSec ?? 1) * 1000)

  useEffect(() => {
    const canvas = canvasRef.current
    if (!canvas) return
    const ctx = canvas.getContext('2d')
    if (!ctx) return
    const w = canvas.width
    const h = canvas.height
    ctx.clearRect(0, 0, w, h)
    ctx.fillStyle = '#070b14'
    ctx.fillRect(0, 0, w, h)

    ctx.strokeStyle = solo === 'ch1' ? 'rgba(56,189,248,0.2)' : '#38bdf8'
    ctx.lineWidth = 1.5
    ctx.beginPath()
    for (let x = 0; x < w; x += 4) {
      const amp = selectedCall ? 10 + Math.abs(Math.sin(x * 0.08)) * 16 : 2
      ctx.moveTo(x, h * 0.28 - amp)
      ctx.lineTo(x, h * 0.28 + amp)
    }
    ctx.stroke()

    ctx.strokeStyle = solo === 'ch0' ? 'rgba(245,158,11,0.2)' : '#f59e0b'
    ctx.beginPath()
    for (let x = 0; x < w; x += 4) {
      const amp = selectedCall ? 8 + Math.abs(Math.cos(x * 0.11)) * 18 : 2
      ctx.moveTo(x, h * 0.72 - amp)
      ctx.lineTo(x, h * 0.72 + amp)
    }
    ctx.stroke()

    const cursorX = Math.round((posMs / durationMs) * w)
    ctx.strokeStyle = '#f43f5e'
    ctx.lineWidth = 2
    ctx.beginPath()
    ctx.moveTo(cursorX, 0)
    ctx.lineTo(cursorX, h)
    ctx.stroke()
  }, [posMs, durationMs, solo, selectedCall])

  const jumpToFieldEvidence = (startMs?: number, endMs?: number) => {
    if (startMs === undefined || endMs === undefined) return
    setPosMs(startMs)
    setSolo('ch1')
    player.setSoloMode('ch1')
    player.jumpToRange(startMs, endMs)
    setPlaying(true)
    notify('已跳转客户原声轨', `区间 ${startMs} 毫秒至 ${endMs} 毫秒`, 'info')
  }

  const togglePlay = async () => {
    if (!selectedCall) return
    if (playing) {
      player.pause()
      setPlaying(false)
      return
    }
    setPlaying(true)
    await player.loadAndPlay(selectedCall.id, selectedCall.durationSec, posMs)
  }

  const startBatch = async () => {
    if (!batchRouteId) {
      notify('请选择外呼业务路由', '新建外呼批次必须绑定一条已激活的真实路由', 'error')
      return
    }
    const reasonText = batchReason.trim()
    const payload: BatchCreateInput = {
      name: batchName.trim() || `外呼批次 ${new Date().toISOString().slice(0, 10)}`,
      route_id: batchRouteId,
      source: batchSource,
    }
    if (reasonText) {
      payload.callback_reason = reasonText
      payload.variables = { callback_reason: reasonText }
    }

    let fallbackCount = 0
    if (batchSource === 'manual') {
      const targets = batchNumbers
        .split(/[\s,;，；]+/)
        .map((s) => s.trim())
        .filter(Boolean)
      if (targets.length === 0) {
        notify('请粘贴目标号码列表', '每行或用逗号分隔输入至少一个待外呼号码', 'error')
        return
      }
      payload.targets = targets
      payload.numbers_text = batchNumbers
      fallbackCount = targets.length
    } else if (batchSource === 'entries') {
      const tag = batchEntryTag.trim()
      if (!tag) {
        notify('请填写档案标签或关键词', '请输入客户档案分组标签或姓名关键词以筛选目标客户', 'error')
        return
      }
      payload.entry_tag = tag
    } else if (batchSource === 'tags') {
      if (batchIncludeTags.length === 0) {
        notify('请选择包含标签', '按客户标签圈选至少需要勾选一个包含标签', 'error')
        return
      }
      payload.include_tags = [...batchIncludeTags]
      if (batchExcludeTags.length > 0) {
        payload.exclude_tags = [...batchExcludeTags]
      }
      fallbackCount = tagPreviewCount ?? 0
    } else {
      const selectedIds = batchBriefIds.length > 0 ? batchBriefIds : pendingBriefs.map((b) => b.id)
      if (selectedIds.length === 0) {
        notify('暂无待回访简报', '当前没有待跟进或已预约回访的简报记录', 'error')
        return
      }
      payload.brief_ids = selectedIds
      fallbackCount = selectedIds.length
    }

    try {
      const res = await apiFetch<BatchCreateResponse>('POST', '/api/v1/batches', payload, true)
      setBatchName('')
      setBatchNumbers('')
      setBatchEntryTag('')
      setBatchBriefIds([])
      setBatchIncludeTags([])
      setBatchExcludeTags([])
      setTagPreviewCount(null)
      setBatchReason('')
      const skippedCount = res.skipped_opt_out ?? 0
      const queuedCount = res.total_count ?? res.queued_count ?? res.queued ?? fallbackCount
      notify(
        '外呼批次已创建',
        `入队 ${queuedCount} 条目标号码${skippedCount > 0 ? `，已自动跳过退订客户 ${skippedCount} 人` : ''}`,
        'success',
      )
      await loadAll()
    } catch (err) {
      notify('批次创建失败', formatUserError(err, '请核对外呼路由状态、目标号码或名单来源'), 'error')
    }
  }

  const exportRecords = async (format: 'csv' | 'json') => {
    try {
      const ext = format === 'csv' ? 'csv' : 'json'
      await downloadWithPoP(
        `/api/v1/records/export?format=${format}`,
        `tone-records-${new Date().toISOString().slice(0, 10)}.${ext}`,
      )
      notify('线索导出已完成', `已下载 ${format.toUpperCase()} 业务台账文件`, 'success')
    } catch (err) {
      notify('导出失败', formatUserError(err, '台账导出未完成，请稍后重试'), 'error')
    }
  }

  const saveEntry = async () => {
    if (!entryName.trim() || !entryPhone.trim()) {
      notify('请填写客户姓名与联系电话', '档案条目至少包含姓名与有效号码', 'error')
      return
    }
    try {
      const tags = entryTags
        .split(/[,，\s]+/)
        .map((s) => s.trim())
        .filter(Boolean)
      const payload = {
        name: entryName.trim(),
        phone: entryPhone.trim(),
        tags,
        note: entryNote.trim(),
        opt_out: entryOptOut,
      }
      if (editingEntryId) {
        await apiFetch('PATCH', `/api/v1/entries/${encodeURIComponent(editingEntryId)}`, payload, true)
        notify('客户档案已更新', entryName.trim(), 'success')
      } else {
        await apiFetch('POST', '/api/v1/entries', payload, true)
        notify('客户档案已新增', entryName.trim(), 'success')
      }
      setEditingEntryId('')
      setEntryName('')
      setEntryPhone('')
      setEntryTags('')
      setEntryNote('')
      setEntryOptOut(false)
      await loadAll()
    } catch (err) {
      notify('保存客户档案失败', formatUserError(err, '请核对号码格式后重试'), 'error')
    }
  }

  const importEntriesCsv = async (rawText: string) => {
    if (!rawText.trim()) {
      notify('请先选择 CSV 文件或粘贴名单内容', '每行格式：姓名,手机号,标签,备注', 'error')
      return
    }
    try {
      const res = await apiFetch<{ imported?: number; skipped?: number }>(
        'POST',
        '/api/v1/entries/import',
        { csv_text: rawText },
        true,
      )
      setCsvImportText('')
      notify(
        '客户档案批量导入完成',
        `成功导入 ${res.imported ?? 0} 条${res.skipped ? `，跳过重复或无效 ${res.skipped} 条` : ''}`,
        'success',
      )
      await loadAll()
    } catch (err) {
      notify('CSV 批量导入失败', formatUserError(err, '请确认 CSV 文件为 UTF-8 编码且包含手机号列'), 'error')
    }
  }

  const handleEntriesCsvFile = async (e: ChangeEvent<HTMLInputElement>) => {
    const file = e.target.files?.[0]
    if (!file) return
    try {
      const text = await file.text()
      setCsvImportText(text)
      await importEntriesCsv(text)
    } catch (err) {
      notify('读取 CSV 文件失败', formatUserError(err, '无法读取所选文件'), 'error')
    } finally {
      e.target.value = ''
    }
  }

  const submitFollowup = async () => {
    if (!selectedBrief || !followupNote.trim()) {
      notify('请填写跟进备注', '每次跟进都会追加至不可覆盖时间轴', 'error')
      return
    }
    try {
      const remindIso = followupRemindAt ? new Date(followupRemindAt).toISOString() : undefined
      const res = await apiFetch<{ brief?: BriefTimelineRow; notes_log?: BriefNoteItem[] }>(
        'POST',
        `/api/v1/briefs/${encodeURIComponent(selectedBrief.id)}/followup`,
        {
          note: followupNote.trim(),
          outcome_tag: followupOutcome,
          intent: followupOutcome,
          status: remindIso ? 'scheduled' : 'in_progress',
          remind_at: remindIso,
          auto_callback: followupAutoCb,
        },
        true,
      )
      setBriefsList((prev) =>
        prev.map((b) =>
          b.id === selectedBrief.id
            ? {
                ...b,
                ...(res.brief ?? {}),
                latest_note: followupNote.trim(),
                notes_log: res.notes_log ?? [
                  ...(b.notes_log ?? []),
                  { at: new Date().toISOString(), note: followupNote.trim(), outcome_tag: followupOutcome },
                ],
              }
            : b,
        ),
      )
      setFollowupNote('')
      notify('多轮跟进已追加', remindIso ? '已预约到期自动提醒' : '已同步更新线索状态', 'success')
    } catch (err) {
      notify('追加跟进失败', formatUserError(err, '跟进记录提交未通过，请稍后重试'), 'error')
    }
  }

  return (
    <div data-testid="page-p4-5" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">统计大盘、外呼与质检</h1>
          {statsCostMicros !== undefined && (
            <span
              data-testid="calls-stats-cost"
              className="rounded-full border border-emerald-400/35 bg-emerald-500/10 px-2.5 py-0.5 tabular-nums text-[11px] font-medium text-emerald-200"
            >
              近七日资费 {formatRmbFromMicros(statsCostMicros)}
            </span>
          )}
        </div>

        <div className="flex items-center gap-3">
          <GlassSearch
            label="检索批次名称或被叫号码"
            hintText="检索批次名称或被叫号码"
            onQueryChange={setQuery}
            layers={[
              {
                value: 'calls',
                label: '话单',
                icon: <span className="text-xs">#</span>,
                items: calls.map((c) => ({ value: c.id, label: `${c.callee} (${c.durationSec}秒)` })),
              },
            ]}
            onAction={(item) => setSelectedCallId(item.value)}
            className="w-60"
          />

          <GlassSelect
            label="工作视图切换"
            value={viewMode}
            onValueChange={(v) => setViewMode((v as 'qa' | 'records' | 'briefs' | 'entries' | 'audits') ?? 'qa')}
            options={[
              { value: 'qa', label: '双轨波形质检台' },
              { value: 'records', label: '跨通话线索与导出' },
              { value: 'briefs', label: '多轮跟进时间轴' },
              { value: 'entries', label: '客户档案库与导入' },
              { value: 'audits', label: '不可删改审计台账' },
            ]}
            className="w-48"
          />

          <GlassActionButton
            size="lg"
            material="tinted"
            className="bg-emerald-600 text-white"
            pendingLabel="清洗入队中"
            successLabel="已创建批次"
            resetAfter={1200}
            onAction={startBatch}
          >
            新建外呼批次
          </GlassActionButton>
        </div>
      </div>

      {/* 7-day Stats KPI strip */}
      <section className="grid grid-cols-2 gap-3 text-xs sm:grid-cols-6">
        {[
          ['近七日总通话', String(stats?.total_calls ?? stats?.total ?? calls.length), 'text-white'],
          ['呼入与外呼', `${stats?.inbound_calls ?? stats?.inbound ?? 0} · ${stats?.outbound_calls ?? stats?.outbound ?? 0}`, 'text-[#81ff07]'],
          ['接通率', `${Math.round((stats?.answer_rate ?? 0) * 100)}%`, 'text-emerald-300'],
          ['智能独立解决率', `${Math.round((stats?.ai_auto_rate ?? 0) * 100)}%`, 'text-emerald-200'],
          ['转人工与拦截', `${Math.round((stats?.takeover_rate ?? 0) * 100)}% · ${Math.round((stats?.guard_rate ?? stats?.guard_intercept_rate ?? 0) * 100)}%`, 'text-amber-300'],
          ['线索与待跟进', `${stats?.record_count ?? stats?.record_cnt ?? recordsList.length} · ${stats?.open_brief_count ?? stats?.open_brief_cnt ?? briefsList.length}`, 'text-[#c4c4c4]'],
        ].map(([lbl, val, cls]) => (
          <div key={lbl} className="rounded-xl border border-white/[0.09] bg-[#171717] p-3">
            <div className="text-[11px] text-[#9b9b9b]">{lbl}</div>
            <div className={`mt-1 tabular-nums text-base font-semibold ${cls}`}>{val}</div>
          </div>
        ))}
      </section>

      {/* Dual-platform multi-queue & concurrent live call wall */}
      <LiveWall onJumpCall={handleJumpToCall} />

      {/* Batch Builder + Active Batches */}
      <section className="space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
        <div className="grid grid-cols-1 gap-3 md:grid-cols-12">
          <Field className="flex flex-col gap-1 md:col-span-3">
            <FieldLabel className="text-[#c4c4c4]">外呼批次名称</FieldLabel>
            <input
              aria-label="外呼批次名称"
              value={batchName}
              onChange={(e) => setBatchName(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
          <Field className="flex flex-col gap-1 md:col-span-3">
            <FieldLabel className="text-[#c4c4c4]">绑定激活路由</FieldLabel>
            <select
              aria-label="绑定激活路由"
              value={batchRouteId}
              onChange={(e) => setBatchRouteId(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
            >
              <option value="">请选择已激活路由</option>
              {routes.map((r) => (
                <option key={r.id} value={r.id}>
                  {r.name}（{r.didOrPrefix}）
                </option>
              ))}
            </select>
          </Field>
          <Field className="flex flex-col gap-1 md:col-span-2">
            <FieldLabel className="text-[#c4c4c4]">目标名单来源</FieldLabel>
            <select
              aria-label="目标名单来源"
              value={batchSource}
              onChange={(e) => setBatchSource(e.target.value as 'manual' | 'entries' | 'briefs' | 'tags')}
              className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
            >
              <option value="manual">粘贴号码列表</option>
              <option value="entries">按档案标签筛选</option>
              <option value="briefs">待回访简报队列</option>
              <option value="tags">按客户标签圈选</option>
            </select>
          </Field>
          {batchSource === 'manual' && (
            <Field className="flex flex-col gap-1 md:col-span-4">
              <FieldLabel className="text-[#c4c4c4]">粘贴号码列表（每行或逗号分隔）</FieldLabel>
              <textarea
                aria-label="粘贴号码列表"
                rows={3}
                value={batchNumbers}
                onChange={(e) => setBatchNumbers(e.target.value)}
                className="rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 py-2 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
          )}
          {batchSource === 'entries' && (
            <Field className="flex flex-col gap-1 md:col-span-4">
              <FieldLabel className="text-[#c4c4c4]">客户档案标签或关键词</FieldLabel>
              <input
                aria-label="客户档案标签或关键词"
                value={batchEntryTag}
                onChange={(e) => setBatchEntryTag(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
          )}
          {batchSource === 'briefs' && (
            <Field className="flex flex-col gap-1.5 md:col-span-12">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <FieldLabel className="text-[#c4c4c4]">勾选待回访简报队列</FieldLabel>
                {pendingBriefs.length > 0 && (
                  <div className="flex items-center gap-2 text-[11px] text-[#9b9b9b]">
                    <span>
                      已选 {batchBriefIds.length} 条（未勾选时默认纳入全部 {pendingBriefs.length} 条待回访简报）
                    </span>
                    <button
                      type="button"
                      onClick={() =>
                        setBatchBriefIds((prev) =>
                          prev.length === pendingBriefs.length ? [] : pendingBriefs.map((b) => b.id),
                        )
                      }
                      className="rounded border border-white/[0.16] bg-white/[0.05] px-2 py-0.5 text-white/85 hover:bg-white/[0.1]"
                    >
                      {batchBriefIds.length === pendingBriefs.length ? '清空勾选' : '全选待回访'}
                    </button>
                  </div>
                )}
              </div>
              {pendingBriefs.length === 0 ? (
                <div className="rounded-lg border border-white/[0.09] bg-white/[0.02] px-3 py-2 text-[#9b9b9b]">
                  暂无待跟进或已预约回访的简报记录
                </div>
              ) : (
                <div
                  role="group"
                  aria-label="待回访简报队列"
                  className="grid max-h-40 grid-cols-1 gap-1.5 overflow-y-auto rounded-lg border border-white/[0.09] bg-white/[0.02] p-2 sm:grid-cols-2"
                >
                  {pendingBriefs.map((br) => {
                    const disp = resolveDisplayCustomer({
                      name: br.customer_name,
                      entryName: br.entry_name,
                      entryId: br.entry_id,
                      phone: br.phone,
                      callId: br.call_id,
                      entryById,
                      entryByPhone,
                      callById,
                    })
                    const checked = batchBriefIds.includes(br.id)
                    return (
                      <label
                        key={br.id}
                        className={`flex cursor-pointer items-start gap-2 rounded-lg border px-2.5 py-1.5 text-left transition ${
                          checked
                            ? 'border-[#81ff07]/40 bg-[#81ff07]/10 text-black font-semibold'
                            : 'border-white/[0.09] bg-white/[0.02] text-white/85 hover:bg-white/[0.05]'
                        }`}
                      >
                        <input
                          type="checkbox"
                          aria-label={`选择回访简报 ${disp.primary}`}
                          checked={checked}
                          onChange={() => toggleBatchBriefId(br.id)}
                          className="mt-0.5 accent-sky-500"
                        />
                        <span className="min-w-0 flex-1">
                          <span className="block truncate font-medium">
                            {disp.primary}
                            {disp.phone && disp.phone !== disp.primary ? ` · ${disp.phone}` : ''}
                          </span>
                          <span className="block truncate text-[11px] text-[#9b9b9b]">
                            {briefStatusLabel(br.status)}
                            {br.title || br.latest_note ? ` · ${br.title || br.latest_note}` : ''}
                          </span>
                        </span>
                      </label>
                    )
                  })}
                </div>
              )}
            </Field>
          )}
          {batchSource === 'tags' && (
            <div className="space-y-3 rounded-xl border border-white/[0.09] bg-white/[0.02] p-3 md:col-span-12" data-testid="batch-tags-builder">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <span className="font-medium text-white">按客户标签组合圈选可外呼客群</span>
                <span
                  data-testid="batch-tag-preview-count"
                  className="rounded-full border border-emerald-400/35 bg-emerald-500/10 px-2.5 py-0.5 tabular-nums text-[11px] font-medium text-emerald-200"
                >
                  {tagPreviewLoading
                    ? '正在测算命中客户数...'
                    : tagPreviewError
                      ? tagPreviewError
                      : tagPreviewCount !== null
                        ? `预计命中可外呼客户 ${tagPreviewCount} 人（已排除退订）`
                        : '请选择包含标签以实时预览命中客户数'}
                </span>
              </div>

              {tagDefs.length === 0 ? (
                <div className="rounded-lg border border-white/[0.09] bg-[#0a0a0a]/50 px-3 py-2 text-[#9b9b9b]">
                  暂无可用客户标签字典，请先在「部门与岗位」页维护客户标签
                </div>
              ) : (
                <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
                  <Field className="flex flex-col gap-1.5">
                    <FieldLabel className="text-[#c4c4c4]">包含标签（需命中已选标签）</FieldLabel>
                    <div
                      role="group"
                      aria-label="包含标签"
                      className="flex flex-wrap gap-1.5 rounded-lg border border-white/[0.09] bg-[#0a0a0a]/50 p-2"
                    >
                      {tagDefs
                        .filter((t) => t.enabled !== false)
                        .map((t) => {
                          const active = batchIncludeTags.includes(t.name)
                          return (
                            <button
                              key={`inc-${t.id}`}
                              type="button"
                              aria-pressed={active}
                              onClick={() => toggleBatchIncludeTag(t.name)}
                              className={`inline-flex items-center gap-1 rounded-full border px-2.5 py-1 text-[11px] font-medium transition ${
                                active
                                  ? 'border-emerald-400/60 bg-emerald-500/20 text-emerald-100'
                                  : t.kind === 'candidate'
                                    ? 'border-dashed border-lime-400/45 bg-[#C4F82A]/5 text-[#C4F82A] hover:bg-[#C4F82A]/15'
                                    : 'border-white/[0.16] bg-white/[0.04] text-white/85 hover:bg-white/[0.1]'
                              }`}
                            >
                              <span>{t.name}</span>
                              {t.kind === 'candidate' && <span className="text-[9px] opacity-80">新提炼</span>}
                            </button>
                          )
                        })}
                    </div>
                  </Field>

                  <Field className="flex flex-col gap-1.5">
                    <FieldLabel className="text-[#c4c4c4]">排除标签（命中则自动剔除）</FieldLabel>
                    <div
                      role="group"
                      aria-label="排除标签"
                      className="flex flex-wrap gap-1.5 rounded-lg border border-white/[0.09] bg-[#0a0a0a]/50 p-2"
                    >
                      {tagDefs
                        .filter((t) => t.enabled !== false)
                        .map((t) => {
                          const active = batchExcludeTags.includes(t.name)
                          return (
                            <button
                              key={`exc-${t.id}`}
                              type="button"
                              aria-pressed={active}
                              onClick={() => toggleBatchExcludeTag(t.name)}
                              className={`inline-flex items-center gap-1 rounded-full border px-2.5 py-1 text-[11px] font-medium transition ${
                                active
                                  ? 'border-rose-400/60 bg-rose-500/20 text-rose-100'
                                  : t.kind === 'candidate'
                                    ? 'border-dashed border-lime-400/45 bg-[#C4F82A]/5 text-[#C4F82A] hover:bg-[#C4F82A]/15'
                                    : 'border-white/[0.16] bg-white/[0.04] text-white/85 hover:bg-white/[0.1]'
                              }`}
                            >
                              <span>{t.name}</span>
                              {t.kind === 'candidate' && <span className="text-[9px] opacity-80">新提炼</span>}
                            </button>
                          )
                        })}
                    </div>
                  </Field>
                </div>
              )}
            </div>
          )}
          <Field className="flex flex-col gap-1 md:col-span-12">
            <FieldLabel className="text-[#c4c4c4]">回访事由与背景说明</FieldLabel>
            <input
              aria-label="回访事由与背景说明"
              value={batchReason}
              onChange={(e) => setBatchReason(e.target.value)}
              className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
          </Field>
        </div>

        {batches.length === 0 ? (
          <div className="text-[#9b9b9b]">暂无运行中的外呼批次</div>
        ) : (
          batches.map((b) => {
            const skippedOptOut = b.skipped_opt_out ?? 0
            const queuedCnt = b.queued_count ?? b.queued ?? 0
            const answeredCnt = b.answered_count ?? b.done ?? b.connected ?? 0
            const failedCnt = b.failed_count ?? b.failed ?? b.unanswered_count ?? 0
            const canceledCnt = b.canceled_count ?? b.canceled ?? 0
            const dialingCnt = b.dialing_count ?? b.dialing ?? 0
            return (
              <div key={b.id} className="space-y-2 border-t border-white/[0.09] pt-2">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-semibold text-white">
                      {b.name} · 状态：{b.status === 'aborted' ? '已急停' : b.status === 'completed' || b.status === 'done' ? '已完成' : '运行中'}
                    </span>
                    {dialingCnt > 0 && (
                      <span className="rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-2 py-0.5 text-[11px] text-[#c4c4c4]">
                        正在呼叫 {dialingCnt} 通
                      </span>
                    )}
                    {skippedOptOut > 0 && (
                      <span
                        data-testid={`batch-optout-hint-${b.id}`}
                        className="rounded-full border border-amber-400/40 bg-amber-500/15 px-2 py-0.5 text-[11px] text-amber-200"
                      >
                        已自动跳过退订客户 {skippedOptOut} 人
                      </span>
                    )}
                  </div>
                  <button
                    type="button"
                    onClick={() =>
                      openModal({
                        kind: 'confirm_slide',
                        title: `急停外呼批次 ${b.name}`,
                        description: '确认后立即停止该批次全部新发起的外呼呼叫。',
                        confirmLabel: '向右滑动确认全批次急停',
                        danger: true,
                        onConfirm: async () => {
                          try {
                            const abortRes = await apiFetch<BatchAbortResponse>(
                              'POST',
                              `/api/v1/batches/${encodeURIComponent(b.id)}/abort`,
                              {},
                              true,
                            )
                            setBatches((prev) =>
                              prev.map((x) => {
                                if (x.id !== b.id) return x
                                const nextCanceled =
                                  abortRes.canceled_count ?? (x.canceled_count ?? x.canceled ?? 0) + (x.queued_count ?? x.queued ?? 0)
                                return {
                                  ...x,
                                  status: 'aborted',
                                  queued: 0,
                                  queued_count: 0,
                                  canceled: nextCanceled,
                                  canceled_count: nextCanceled,
                                }
                              }),
                            )
                            notify('外呼批次已急停', '已停止全部新发起的外呼任务', 'success')
                            await loadAll()
                          } catch (err) {
                            notify('急停操作失败', formatUserError(err, '无法停止该外呼批次'), 'error')
                            throw err
                          }
                        },
                      })
                    }
                    className="rounded-lg bg-rose-600 px-3 py-1 font-medium text-white"
                  >
                    全批次急停
                  </button>
                </div>
                {b.callback_reason && (
                  <div className="text-[11px] text-[#c4c4c4]">回访事由：{b.callback_reason}</div>
                )}
                <div className="grid grid-cols-2 gap-2 text-center sm:grid-cols-6">
                  {[
                    ['目标总数', b.total_count ?? b.total ?? 0],
                    ['待拨队列', queuedCnt],
                    ['已接通', answeredCnt],
                    ['未接通', failedCnt],
                    ['已取消', canceledCnt],
                    ['提取线索', b.record_count ?? b.confirmed ?? 0],
                  ].map(([lbl, cnt]) => (
                    <div key={String(lbl)} className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-2">
                      <div className="text-[#9b9b9b]">{lbl}</div>
                      <div className="mt-0.5 tabular-nums text-sm font-semibold text-white">{cnt}</div>
                    </div>
                  ))}
                </div>
              </div>
            )
          })
        )}
      </section>

      {viewMode === 'qa' && (
        <div className="space-y-4">
          {calls.length > 0 && (
            <section
              data-testid="qa-calls-list"
              className="rounded-2xl border border-white/[0.09] bg-[#171717] p-3 text-xs"
            >
              <div className="mb-2 flex items-center justify-between">
                <span className="font-semibold text-white">质检话单列表（{calls.length}）</span>
                <span className="text-[11px] text-[#9b9b9b]">点选话单查看波形，点击标签打开客户变更记录</span>
              </div>
              <div className="flex gap-2 overflow-x-auto pb-1">
                {calls
                  .filter((c) => !query || c.callee.includes(query) || c.caller.includes(query) || c.id.includes(query))
                  .slice(0, 12)
                  .map((c) => {
                    const cMeta = c as CallWithMeta
                    const cEntry = resolveCallEntry(c)
                    const cEntryId = c.entryId || c.entry_id || cEntry?.id || ''
                    const cName = c.customerName || c.customer_name || c.entryName || c.entry_name || cEntry?.name || c.callee
                    const cPhone = c.direction === 'inbound' ? c.caller : c.callee
                    const cTags = [...normalizeTags(c.tags), ...normalizeTags(cEntry?.tags)]
                    const isSel = selectedCall?.id === c.id
                    return (
                      <div
                        key={c.id}
                        role="button"
                        tabIndex={0}
                        data-testid={`qa-call-item-${c.id}`}
                        onClick={() => setSelectedCallId(c.id)}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter' || e.key === ' ') {
                            e.preventDefault()
                            setSelectedCallId(c.id)
                          }
                        }}
                        className={`min-w-52 shrink-0 cursor-pointer space-y-1.5 rounded-xl border p-2.5 text-left transition ${
                          isSel
                            ? 'border-sky-400/60 bg-[#81ff07]/10'
                            : 'border-white/[0.09] bg-white/[0.03] hover:bg-white/[0.06]'
                        }`}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="truncate font-medium text-white">{cName}</span>
                          <span className="tabular-nums text-[10px] text-[#9b9b9b]">{c.durationSec}秒</span>
                        </div>
                        <div className="flex items-center justify-between gap-2 text-[11px] text-[#9b9b9b]">
                          <span className="font-mono">{cPhone}</span>
                          {cEntryId && (
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation()
                                setTagDrawerTarget({ entryId: cEntryId, customerName: cName, phone: cPhone })
                              }}
                              className="text-[10px] text-[#81ff07] hover:underline"
                            >
                              查看标签记录
                            </button>
                          )}
                        </div>
                        <CustomerTagBadges
                          tags={cTags}
                          addedTags={c.added_tags}
                          candidateTags={cMeta.candidate_tags}
                          onTagClick={
                            cEntryId
                              ? () => setTagDrawerTarget({ entryId: cEntryId, customerName: cName, phone: cPhone })
                              : undefined
                          }
                        />
                      </div>
                    )
                  })}
              </div>
            </section>
          )}
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-7 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
            <div className="flex flex-wrap items-center justify-between gap-2 text-xs">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-semibold text-white">
                  通话波形{selectedCall ? `（${selectedCall.callee}）` : ''}
                </span>
                {selectedCallChainBadge && (
                  <span
                    data-testid="qa-call-chain-badge"
                    className={`rounded-full border px-2 py-0.5 text-[10px] font-medium ${selectedCallChainBadge.className}`}
                  >
                    {selectedCallChainBadge.label}
                  </span>
                )}
                {selectedCallCostMicros !== undefined && (
                  <span
                    data-testid="qa-call-cost"
                    className="rounded-full border border-white/[0.16] bg-white/[0.04] px-2 py-0.5 tabular-nums text-[10px] text-white/85"
                  >
                    资费 {formatRmbFromMicros(selectedCallCostMicros)}
                  </span>
                )}
              </div>
              <span className="font-mono text-emerald-300">{selectedCall?.watermarkPayload || '未选中通话'}</span>
            </div>

            {selectedCall && (() => {
              const selMeta = selectedCall as CallWithMeta
              const selEntry = resolveCallEntry(selectedCall)
              const selEntryId = selectedCall.entryId || selectedCall.entry_id || selEntry?.id || ''
              const selName =
                selectedCall.customerName ||
                selectedCall.customer_name ||
                selectedCall.entryName ||
                selectedCall.entry_name ||
                selEntry?.name ||
                selectedCall.callee
              const selPhone = selectedCall.direction === 'inbound' ? selectedCall.caller : selectedCall.callee
              const selTags = [...normalizeTags(selectedCall.tags), ...normalizeTags(selEntry?.tags)]
              if (
                selTags.length === 0 &&
                (selectedCall.added_tags?.length ?? 0) === 0 &&
                (selMeta.candidate_tags?.length ?? 0) === 0 &&
                !selEntryId
              ) {
                return null
              }
              return (
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-white/[0.09] bg-white/[0.02] px-3 py-2 text-xs">
                  <CustomerTagBadges
                    tags={selTags}
                    addedTags={selectedCall.added_tags}
                    candidateTags={selMeta.candidate_tags}
                    size="sm"
                    onTagClick={
                      selEntryId
                        ? () => setTagDrawerTarget({ entryId: selEntryId, customerName: selName, phone: selPhone })
                        : undefined
                    }
                  />
                  {selEntryId && (
                    <button
                      type="button"
                      onClick={() =>
                        setTagDrawerTarget({ entryId: selEntryId, customerName: selName, phone: selPhone })
                      }
                      className="rounded-lg border border-sky-400/35 bg-[#81ff07]/10 px-2.5 py-1 text-[11px] font-medium text-[#c4c4c4] hover:brightness-105/20"
                    >
                      查看标签记录
                    </button>
                  )}
                </div>
              )
            })()}

            <canvas
              ref={canvasRef}
              width={640}
              height={120}
              aria-label="双声道波形图"
              className="h-30 w-full rounded-xl border border-white/[0.09]"
            />

            <SliderField
              label="播放进度"
              value={posMs}
              min={0}
              max={durationMs}
              step={20}
              onValueChange={(v) => setPosMs(v)}
            />

            <div className="flex h-10 items-center justify-between">
              <GlassButtonGroup size="md">
                <GlassButtonGroupItem onClick={() => void togglePlay()}>
                  {playing ? '暂停' : '播放'}
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    setSolo('ch0')
                    player.setSoloMode('ch0')
                  }}
                >
                  仅听己方轨
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    setSolo('ch1')
                    player.setSoloMode('ch1')
                  }}
                >
                  仅听客户轨
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    const guardUtt = selectedCall?.utterances.find((u) => u.guardHit)
                    if (guardUtt) jumpToFieldEvidence(guardUtt.startMs, guardUtt.endMs)
                  }}
                >
                  跳至敏感词帧
                </GlassButtonGroupItem>
              </GlassButtonGroup>

              <button
                type="button"
                disabled={!selectedCall}
                onClick={async () => {
                  if (!selectedCall) return
                  try {
                    const res = await apiFetch<{ valid: boolean; reason?: string }>(
                      'POST',
                      '/api/v1/seal/verify',
                      { wav_b64: '', manifest: { call_id: selectedCall.id } },
                      true,
                    )
                    setSealReport(
                      res.valid
                        ? '录音存证逐秒摘要链验证通过 · 数字水印完好'
                        : `存证验真异常：${res.reason ?? '检测到摘要链断点'}`,
                    )
                    notify(
                      res.valid ? '离线存证验真通过' : '存证验真告警',
                      res.valid ? '录音完整无篡改' : res.reason ?? '检测到篡改痕迹',
                      res.valid ? 'success' : 'error',
                    )
                  } catch (err) {
                    notify('验真请求失败', formatUserError(err, '录音存证验真服务暂不可用'), 'error')
                  }
                }}
                className="h-9 rounded-full border border-emerald-400/40 bg-emerald-500/15 px-3 text-xs text-emerald-200 disabled:opacity-40"
              >
                存证验真
              </button>
            </div>
            <div className="text-[11px] text-[#9b9b9b]">{sealReport}</div>
          </section>

          <section className="col-span-5 space-y-2.5 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
            <div className="flex items-center justify-between">
              <h2 className="font-semibold text-white">采集记录与原声定位</h2>
              <button
                type="button"
                disabled={!selectedCall}
                onClick={() => {
                  if (!selectedCall) return
                  openModal({
                    kind: 'confirm_slide',
                    title: '导出录音存证包',
                    description: '包含原始双轨录音、数字存证清单与验真报告，操作将记入不可篡改审计台账。',
                    confirmLabel: '向右滑动复核导出',
                    onConfirm: async () => {
                      try {
                        await downloadWithPoP(
                          `/api/v1/calls/${encodeURIComponent(selectedCall.id)}/export-evidence`,
                          `tone-evidence-${selectedCall.id}.zip`,
                        )
                        notify('存证包已导出', '已记入高敏审计台账', 'success')
                      } catch (err) {
                        notify('存证导出失败', formatUserError(err, '存证包导出未通过，请核对权限'), 'error')
                        throw err
                      }
                    },
                  })
                }}
                className="rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 py-1 text-white/85 hover:bg-white/[0.1] disabled:opacity-40"
              >
                导出存证
              </button>
            </div>

            {!selectedCall || selectedCall.records.length === 0 ? (
              <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-[#9b9b9b]">
                {loadError || '暂无可选话单或采集记录'}
              </div>
            ) : (
              selectedCall.records.map((rec) => (
                <button
                  key={rec.key}
                  type="button"
                  onClick={() => jumpToFieldEvidence(rec.startMs, rec.endMs)}
                  className="flex w-full items-center justify-between rounded-xl border border-amber-500/30 bg-amber-500/10 p-3 text-left hover:bg-amber-500/20"
                >
                  <div>
                    <div className="text-[#c4c4c4]">{rec.label}</div>
                    <div className="mt-0.5 text-sm font-semibold text-white">{rec.value}</div>
                  </div>
                  <span className="tabular-nums font-mono text-[11px] text-amber-300">
                    客户原声 {rec.startMs}ms - {rec.endMs}ms
                  </span>
                </button>
              ))
            )}
          </section>
        </div>
        </div>
      )}

      {viewMode === 'records' && (
        <section className="space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs">
          <div className="flex items-center justify-between">
            <h2 className="font-semibold text-white">跨通话客户原声线索台账（{recordsList.length}）</h2>
            <div className="flex gap-2">
              <button
                type="button"
                onClick={() => void exportRecords('csv')}
                className="rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-1 text-[#c4c4c4] hover:brightness-105/25"
              >
                导出 CSV
              </button>
              <button
                type="button"
                onClick={() => void exportRecords('json')}
                className="rounded-lg border border-white/[0.16] bg-white/[0.06] px-3 py-1 text-white/85 hover:bg-white/[0.12]"
              >
                导出 JSON
              </button>
            </div>
          </div>

          <table className="w-full text-left">
            <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
              <tr className="h-9">
                <th className="px-3">客户</th>
                <th className="px-3">记录编号</th>
                <th className="px-3">关联通话</th>
                <th className="px-3">意向等级</th>
                <th className="px-3">状态</th>
                <th className="px-3">提取字段摘要</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {recordsList.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-3 py-8 text-center text-[#9b9b9b]">
                    暂无跨通话提取线索
                  </td>
                </tr>
              ) : (
                recordsList.map((r) => {
                  const entriesPairs = r.data ? Object.entries(r.data).filter(([, v]) => v !== null && v !== undefined && String(v).trim() !== '') : []
                  const customer = resolveDisplayCustomer({
                    name: r.customer_name,
                    entryName: r.entry_name,
                    entryId: r.entry_id,
                    phone: r.phone,
                    callId: r.call_id,
                    entryById,
                    entryByPhone,
                    callById,
                  })
                  return (
                    <tr
                      key={r.id}
                      onClick={() => {
                        if (r.call_id) {
                          setSelectedCallId(r.call_id)
                          setViewMode('qa')
                        }
                      }}
                      className="cursor-pointer hover:bg-white/[0.03]"
                    >
                      <td className="px-3 py-2">
                        <div className="font-medium text-white">{customer.primary}</div>
                        {customer.phone && customer.primary !== customer.phone && (
                          <div className="font-mono text-[11px] text-[#9b9b9b]">{customer.phone}</div>
                        )}
                      </td>
                      <td className="px-3 py-2 font-mono text-[#81ff07]">{r.id}</td>
                      <td className="px-3 py-2 font-mono text-[#c4c4c4]">{r.call_id || '—'}</td>
                      <td className="px-3 py-2 text-amber-300">{intentLabel(r.intent)}</td>
                      <td className="px-3 py-2 text-emerald-300">{r.status === 'confirmed' ? '已核验' : r.status || '—'}</td>
                      <td className="px-3 py-2">
                        {entriesPairs.length === 0 ? (
                          <span className="text-[#9b9b9b]">—</span>
                        ) : (
                          <div className="flex flex-wrap gap-1.5">
                            {entriesPairs.map(([k, v]) => (
                              <span
                                key={k}
                                className="inline-flex items-center gap-1 rounded-full border border-[#81ff07]/40 bg-[#81ff07]/10 px-2 py-0.5 text-[11px] text-black font-semibold"
                              >
                                <span className="text-[#c4c4c4]">{schemaFieldLabels[k] || k}</span>
                                <span className="font-medium text-white">{String(v)}</span>
                              </span>
                            ))}
                          </div>
                        )}
                      </td>
                    </tr>
                  )
                })
              )}
            </tbody>
          </table>
        </section>
      )}

      {viewMode === 'entries' && (
        <div className="grid grid-cols-12 gap-4 text-xs">
          <section className="col-span-8 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
            <div className="flex items-center justify-between">
              <h2 className="font-semibold text-white">客户档案库（{entries.length}）</h2>
              <label className="cursor-pointer rounded-lg border border-[#81ff07]/40 bg-[#81ff07]/10 px-3 py-1 text-[#c4c4c4] hover:brightness-105/25">
                导入 CSV 名单
                <input
                  type="file"
                  aria-label="选择客户档案 CSV 文件"
                  accept=".csv,text/csv,text/plain"
                  onChange={(e) => void handleEntriesCsvFile(e)}
                  className="hidden"
                />
              </label>
            </div>

            <table className="w-full text-left">
              <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
                <tr className="h-9">
                  <th className="px-3">姓名</th>
                  <th className="px-3">联系电话</th>
                  <th className="px-3">标签</th>
                  <th className="px-3">外呼状态</th>
                  <th className="px-3">操作</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-white/5">
                {entries.length === 0 ? (
                  <tr>
                    <td colSpan={5} className="px-3 py-8 text-center text-[#9b9b9b]">
                      暂无客户档案，可在右侧新增单条或点击上方导入 CSV 名单
                    </td>
                  </tr>
                ) : (
                  entries
                    .filter((e) => !query || e.name.includes(query) || e.phone.includes(query))
                    .map((e) => (
                      <tr key={e.id} className="h-9 hover:bg-white/[0.03]">
                        <td className="px-3 text-white">{e.name}</td>
                        <td className="px-3 font-mono text-[#81ff07]">{e.phone}</td>
                        <td className="px-3 py-1.5 text-[#c4c4c4]">
                          {normalizeTags(e.tags).length > 0 ? (
                            <>
                              <span className="sr-only">{normalizeTags(e.tags).join('、')}</span>
                              <CustomerTagBadges
                                tags={normalizeTags(e.tags)}
                                onTagClick={() =>
                                  setTagDrawerTarget({ entryId: e.id, customerName: e.name, phone: e.phone })
                                }
                              />
                            </>
                          ) : (
                            '—'
                          )}
                        </td>
                        <td className="px-3">
                          <span className={e.opt_out ? 'text-rose-300' : 'text-emerald-300'}>
                            {e.opt_out ? '已退订禁呼' : '可外呼'}
                          </span>
                        </td>
                        <td className="flex items-center gap-2 px-3 py-2">
                          <button
                            type="button"
                            onClick={() =>
                              setTagDrawerTarget({ entryId: e.id, customerName: e.name, phone: e.phone })
                            }
                            className="text-emerald-300 hover:underline"
                          >
                            查看标签记录
                          </button>
                          <button
                            type="button"
                            onClick={() => {
                              setEditingEntryId(e.id)
                              setEntryName(e.name)
                              setEntryPhone(e.phone)
                              setEntryTags(normalizeTags(e.tags).join(', '))
                              setEntryNote(e.note ?? (typeof e.attrs?.note === 'string' ? e.attrs.note : ''))
                              setEntryOptOut(Boolean(e.opt_out))
                            }}
                            className="text-[#81ff07] hover:underline"
                          >
                            编辑
                          </button>
                          <button
                            type="button"
                            onClick={async () => {
                              try {
                                await apiFetch('DELETE', `/api/v1/entries/${encodeURIComponent(e.id)}`, undefined, true)
                                setEntries((prev) => prev.filter((x) => x.id !== e.id))
                                notify('客户档案已删除', e.name, 'success')
                              } catch (err) {
                                notify('删除档案失败', formatUserError(err, '无法删除该档案条目'), 'error')
                              }
                            }}
                            className="text-rose-300 hover:underline"
                          >
                            删除
                          </button>
                        </td>
                      </tr>
                    ))
                )}
              </tbody>
            </table>
          </section>

          <aside className="col-span-4 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
            <div className="flex items-center justify-between">
              <span className="font-semibold text-white">{editingEntryId ? '编辑客户档案' : '新增客户档案'}</span>
              {editingEntryId && (
                <button
                  type="button"
                  onClick={() => {
                    setEditingEntryId('')
                    setEntryName('')
                    setEntryPhone('')
                    setEntryTags('')
                    setEntryNote('')
                    setEntryOptOut(false)
                  }}
                  className="text-[11px] text-[#81ff07] hover:underline"
                >
                  取消编辑
                </button>
              )}
            </div>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">客户姓名</FieldLabel>
              <input
                aria-label="客户姓名"
                value={entryName}
                onChange={(e) => setEntryName(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">联系电话</FieldLabel>
              <input
                aria-label="联系电话"
                value={entryPhone}
                onChange={(e) => setEntryPhone(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">分组标签（逗号分隔）</FieldLabel>
              <input
                aria-label="分组标签"
                value={entryTags}
                onChange={(e) => setEntryTags(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-[#c4c4c4]">备注信息</FieldLabel>
              <input
                aria-label="备注信息"
                value={entryNote}
                onChange={(e) => setEntryNote(e.target.value)}
                className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>
            <label className="inline-flex items-center gap-2 text-[#c4c4c4]">
              <input
                type="checkbox"
                checked={entryOptOut}
                onChange={(e) => setEntryOptOut(e.target.checked)}
                className="size-4 accent-rose-500"
              />
              <span>标记为退订禁呼（自动从外呼批次剔除）</span>
            </label>
            <button
              type="button"
              onClick={() => void saveEntry()}
              className="w-full rounded-lg bg-[#81ff07] py-2 font-medium text-black font-semibold hover:brightness-105"
            >
              {editingEntryId ? '保存修改' : '添加至客户档案库'}
            </button>

            <div className="space-y-2 border-t border-white/[0.09] pt-3">
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[#c4c4c4]">粘贴 CSV 批量导入（每行：姓名,号码,标签）</FieldLabel>
                <textarea
                  aria-label="粘贴 CSV 批量导入"
                  rows={3}
                  value={csvImportText}
                  onChange={(e) => setCsvImportText(e.target.value)}
                  className="rounded-lg border border-white/[0.09] bg-white/[0.04] p-2 font-mono text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
              </Field>
              <button
                type="button"
                onClick={() => void importEntriesCsv(csvImportText)}
                className="w-full rounded-lg border border-emerald-400/40 bg-emerald-500/15 py-1.5 font-medium text-emerald-200 hover:bg-emerald-500/25"
              >
                执行批量导入
              </button>
            </div>
          </aside>
        </div>
      )}

      {viewMode === 'briefs' && (
        <div className="grid grid-cols-12 gap-4 text-xs">
          <section className="col-span-5 space-y-2 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
            <h2 className="font-semibold text-white">待办与预约回访单（{briefsList.length}）</h2>
            {briefsList.length === 0 ? (
              <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-[#9b9b9b]">
                暂无待跟进回访单
              </div>
            ) : (
              briefsList.map((b) => {
                const customer = resolveDisplayCustomer({
                  name: b.customer_name,
                  entryName: b.entry_name || b.title,
                  entryId: b.entry_id,
                  phone: b.phone,
                  callId: b.call_id,
                  entryById,
                  entryByPhone,
                  callById,
                })
                const showAutoCallback = Boolean(b.auto_callback) && b.status === 'scheduled'
                return (
                  <button
                    key={b.id}
                    type="button"
                    onClick={() => setSelectedBriefId(b.id)}
                    className={`w-full rounded-xl border p-3 text-left ${
                      selectedBrief?.id === b.id
                        ? 'border-[#81ff07]/40 bg-[#81ff07]/10'
                        : 'border-white/[0.09] bg-white/[0.03]'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2 font-medium text-white">
                      <span className="truncate">
                        {customer.primary}
                        {customer.phone && customer.primary !== customer.phone ? (
                          <span className="ml-1.5 font-mono text-[11px] font-normal text-[#9b9b9b]">
                            {customer.phone}
                          </span>
                        ) : null}
                      </span>
                      <div className="flex shrink-0 items-center gap-1.5">
                        {showAutoCallback && (
                          <span className="rounded-full border border-emerald-400/40 bg-emerald-500/15 px-2 py-0.5 text-[10px] font-medium text-emerald-200">
                            到点自动回拨
                          </span>
                        )}
                        <span className="text-[11px] text-amber-300">{briefStatusLabel(b.status)}</span>
                      </div>
                    </div>
                    <div className="mt-1 truncate text-[#c4c4c4]">{b.latest_note || '暂无跟进备注'}</div>
                    {b.remind_at && (
                      <div className="mt-1 font-mono text-[11px] text-[#81ff07]">预约提醒：{b.remind_at}</div>
                    )}
                  </button>
                )
              })
            )}
          </section>

          <section className="col-span-7 space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
            <h2 className="font-semibold text-white">多轮跟进时间轴与到期预约</h2>
            {selectedBrief ? (
              <>
                <div className="max-h-48 space-y-2 overflow-y-auto rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
                  {(selectedBrief.notes_log ?? []).length === 0 ? (
                    <div className="text-[#9b9b9b]">暂无历史跟进记录，提交后将按时间顺序追加</div>
                  ) : (
                    (selectedBrief.notes_log ?? []).map((item, idx) => (
                      <div key={idx} className="rounded-lg border border-white/[0.09] bg-white/[0.03] p-2">
                        <div className="flex items-center justify-between text-[11px] text-[#9b9b9b]">
                          <span>
                            {item.actor || '坐席'} · {intentLabel(item.outcome_tag)}
                          </span>
                          <span className="font-mono">{item.at || '—'}</span>
                        </div>
                        <div className="mt-1 text-white">{item.note}</div>
                      </div>
                    ))
                  )}
                </div>

                <div className="grid grid-cols-2 gap-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">意向与结果标签</FieldLabel>
                    <select
                      aria-label="意向与结果标签"
                      value={followupOutcome}
                      onChange={(e) => setFollowupOutcome(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-3 text-white"
                    >
                      <option value="high">高意向待推进</option>
                      <option value="medium">常规跟进中</option>
                      <option value="low">暂缓观察</option>
                      <option value="rejected">明确拒绝</option>
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-[#c4c4c4]">下次到点提醒时间（选填）</FieldLabel>
                    <input
                      aria-label="下次到点提醒时间"
                      type="datetime-local"
                      value={followupRemindAt}
                      onChange={(e) => setFollowupRemindAt(e.target.value)}
                      className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </Field>
                </div>

                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[#c4c4c4]">追加跟进备注</FieldLabel>
                  <textarea
                    aria-label="追加跟进备注"
                    rows={2}
                    value={followupNote}
                    onChange={(e) => setFollowupNote(e.target.value)}
                    className="rounded-lg border border-white/[0.09] bg-white/[0.04] p-2.5 text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>

                <div className="flex items-center justify-between">
                  <label className="inline-flex cursor-pointer items-center gap-2 text-[#c4c4c4]">
                    <input
                      type="checkbox"
                      aria-label="到点自动入队智能回拨"
                      checked={followupAutoCb}
                      onChange={(e) => setFollowupAutoCb(e.target.checked)}
                      className="size-4 accent-sky-500"
                    />
                    <span>到点自动入队智能回拨</span>
                  </label>
                  <button
                    type="button"
                    onClick={() => void submitFollowup()}
                    className="h-9 rounded-full bg-[#81ff07] px-4 font-medium text-black font-semibold hover:brightness-105"
                  >
                    追加跟进记录
                  </button>
                </div>
              </>
            ) : (
              <div className="text-[#9b9b9b]">选中左侧跟进单后可查看完整多轮时间轴</div>
            )}
          </section>
        </div>
      )}

      {viewMode === 'audits' && (
        <section className="overflow-hidden rounded-2xl border border-white/[0.09] bg-[#171717]">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-white/[0.09] bg-white/[0.04] text-[#9b9b9b]">
              <tr className="h-9">
                <th className="px-3">序号</th>
                <th className="px-3">操作员</th>
                <th className="px-3">动作</th>
                <th className="px-3">认证因子</th>
                <th className="px-3">摘要</th>
                <th className="px-3">完整性摘要</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {audits.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-3 py-8 text-center text-[#9b9b9b]">
                    暂无审计日志记录
                  </td>
                </tr>
              ) : (
                audits
                  .filter((a) => !query || a.summary.includes(query) || a.actor.includes(query))
                  .map((a) => (
                    <tr key={a.id} className="h-9">
                      <td className="px-3 tabular-nums text-[#9b9b9b]">{a.seq}</td>
                      <td className="px-3 text-white">{a.actor}</td>
                      <td className="px-3 font-mono text-[#81ff07]">{a.action}</td>
                      <td className="px-3 text-emerald-300">{a.authFactor}</td>
                      <td className="px-3 text-white/85">{a.summary}</td>
                      <td className="px-3 font-mono text-[#9b9b9b]">{a.rowHash}</td>
                    </tr>
                  ))
              )}
            </tbody>
          </table>
        </section>
      )}
      {tagDrawerTarget && (
        <CustomerTagsDrawer
          entryId={tagDrawerTarget.entryId}
          customerName={tagDrawerTarget.customerName}
          phone={tagDrawerTarget.phone}
          onClose={() => setTagDrawerTarget(null)}
          onJumpCall={handleJumpToCall}
          onUpdated={(updated) => {
            setEntries((prev) =>
              prev.map((item) =>
                item.id === updated.entry_id
                  ? {
                      ...item,
                      tags: updated.tags,
                      opt_out: typeof updated.opt_out === 'boolean' ? updated.opt_out : item.opt_out,
                    }
                  : item,
              ),
            )
          }}
        />
      )}
    </div>
  )
}
