import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { SliderField, SwitchField, useGlassEnv } from '../../components/controls-gate'
import { CustomerTagBadges, CustomerTagsDrawer, LiveWall } from '../../components/live-wall'
import { PipelineStrip } from '../../components/pipeline'
import { ToneAura, type ToneAuraState } from '../../components/tone-aura'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassCard } from '../../components/liquid-glass/glass-card'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import { formatUserError } from '../../err/biz-err'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import { getEntryTags } from '../../lib/tags-api'
import type {
  BriefItem,
  CallSteeredEvent,
  CallTaggedEvent,
  CallTransferEvent,
  GateState,
  LiveCallItem,
  RecordFieldItem,
  RouteItem,
  UtteranceItem,
  VoiceCallState,
} from '../../lib/types'
import { createSoftphoneController, type IncomingCallOffer, type SoftphoneController } from '../../rtc/softphone'

interface SchemaDef {
  id: string
  code?: string
  title?: string
  name?: string
  spec?: unknown
}

function extractPhoneSchemaFields(spec: unknown): Array<{ key: string; label: string; needEvidence: boolean }> {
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
  const out: Array<{ key: string; label: string; needEvidence: boolean }> = []
  for (const entry of list) {
    if (!entry || typeof entry !== 'object') continue
    const rec = entry as Record<string, unknown>
    const key = String(rec.key ?? '').trim()
    const label = String(rec.label ?? key).trim()
    if (!key) continue
    const needEvidence =
      rec.needEvidence !== undefined
        ? Boolean(rec.needEvidence)
        : rec.need_evidence !== undefined
          ? Boolean(rec.need_evidence)
          : true
    out.push({ key, label, needEvidence })
  }
  return out
}

function unwrapEventRecord(raw: unknown): Record<string, unknown> | null {
  let obj: unknown = raw
  if (typeof obj === 'string') {
    try {
      obj = JSON.parse(obj) as unknown
    } catch {
      return null
    }
  }
  if (!obj || typeof obj !== 'object') return null
  const rec = obj as Record<string, unknown>
  if (rec.payload && typeof rec.payload === 'object') {
    return rec.payload as Record<string, unknown>
  }
  return rec
}

function parseSteeredEvent(raw: unknown): CallSteeredEvent | null {
  const rec = unwrapEventRecord(raw)
  if (!rec) return null
  const directive = String(rec.directive ?? '').trim()
  if (!directive) return null
  return {
    call_id: String(rec.call_id ?? rec.callId ?? '').trim(),
    directive,
    speak_now: Boolean(rec.speak_now ?? rec.speakNow),
    server_ts: typeof rec.server_ts === 'number' ? rec.server_ts : undefined,
  }
}

function parseTransferEvent(raw: unknown): CallTransferEvent | null {
  const rec = unwrapEventRecord(raw)
  if (!rec) return null
  const callId = String(rec.call_id ?? rec.callId ?? '').trim()
  const reason = String(rec.reason ?? '').trim()
  const summary = String(rec.summary ?? '').trim()
  if (!callId && !reason && !summary) return null
  return {
    call_id: callId,
    mode: String(rec.mode ?? 'seat').trim() || 'seat',
    target: String(rec.target ?? '').trim() || undefined,
    reason: reason || '协同助手已申请人工接管当前通话',
    summary: summary || undefined,
    caller: String(rec.caller ?? rec.phone ?? '').trim() || undefined,
    customer_name: String(rec.customer_name ?? rec.customerName ?? '').trim() || undefined,
    server_ts: typeof rec.server_ts === 'number' ? rec.server_ts : undefined,
  }
}

function transferModeLabel(mode?: string): string {
  return mode === 'duty_phone' ? '值班专线外溢' : '转接人工专席'
}

function briefRiskLabel(risk?: BriefItem['risk']): string {
  switch (risk) {
    case 'critical':
      return '紧急'
    case 'high':
      return '重点'
    default:
      return '常规'
  }
}

const VOICE_STATE_META: Record<VoiceCallState, { label: string; dotClass: string; pillClass: string }> = {
  standby: {
    label: '待机休眠',
    dotClass: 'bg-slate-400',
    pillClass: 'border-white/[0.16] bg-white/[0.04] text-[#c4c4c4]',
  },
  live: {
    label: '实时对话中',
    dotClass: 'bg-emerald-400',
    pillClass: 'border-emerald-400/40 bg-emerald-500/15 text-emerald-200',
  },
  task_running: {
    label: '后台处理中',
    dotClass: 'bg-sky-400',
    pillClass: 'border-[#81ff07]/40 bg-[#81ff07]/10 text-[#c4c4c4]',
  },
  takeover: {
    label: '已转人工接管',
    dotClass: 'bg-amber-400',
    pillClass: 'border-amber-400/40 bg-amber-500/15 text-amber-200',
  },
}

function derivePhoneAuraState(opts: {
  callState: string
  voiceCallState: VoiceCallState
  hasTransferPending: boolean
  hasIncomingRinging: boolean
  audioLevels: { ch0: number; ch1: number }
  utterances: UtteranceItem[]
}): ToneAuraState {
  if (opts.hasTransferPending || opts.hasIncomingRinging || opts.callState === 'RINGING') {
    return 'attention'
  }
  const active =
    opts.callState === 'IN_CALL' ||
    opts.voiceCallState === 'live' ||
    opts.voiceCallState === 'takeover' ||
    opts.voiceCallState === 'task_running'
  if (!active) return 'idle'
  if (opts.audioLevels.ch0 > opts.audioLevels.ch1 && opts.audioLevels.ch0 > 0.08) {
    return 'speaking'
  }
  if (opts.audioLevels.ch1 > opts.audioLevels.ch0 && opts.audioLevels.ch1 > 0.08) {
    return 'listening'
  }
  const last = opts.utterances.length > 0 ? opts.utterances[opts.utterances.length - 1] : undefined
  if (last?.channel === 0) return 'speaking'
  if (last?.channel === 1) return 'listening'
  if (opts.voiceCallState === 'takeover') return 'speaking'
  return 'listening'
}

export function PhonePage() {
  const {
    callState,
    setCallState,
    voiceCallState,
    setVoiceCallState,
    seatState,
    setSeatState,
    activeCalls,
    liveUtterances,
    audioLevels,
    openModal,
    notify,
    draftText,
    setDraftText,
    setActiveBriefId,
    dueReminders,
    dismissReminder,
  } = useAppStore()
  const { liteMode, fallbackActive, setLiteMode } = useGlassEnv()

  const softphoneRef = useRef<SoftphoneController | null>(null)
  const [dialQuery, setDialQuery] = useState('')
  const [incomingCall, setIncomingCall] = useState<IncomingCallOffer | null>(null)
  const [muted, setMuted] = useState(false)
  const [held, setHeld] = useState(false)
  const [gain, setGain] = useState(72)
  const [headsets, setHeadsets] = useState<string[]>(['默认通信耳麦'])
  const [rightTab, setRightTab] = useState<'records' | 'briefs'>('records')
  const [gateState, setGateState] = useState<GateState>('locked')
  const [protectedMeta, setProtectedMeta] = useState<string>('')
  const [schemas, setSchemas] = useState<SchemaDef[]>([])
  const [routes, setRoutes] = useState<RouteItem[]>([])
  const [selectedSchemaId, setSelectedSchemaId] = useState<string>('')
  const [records, setRecords] = useState<RecordFieldItem[]>([])
  const [activeFieldKey, setActiveFieldKey] = useState<string>('')
  const [briefs, setBriefs] = useState<BriefItem[]>([])
  const [selectedBriefId, setSelectedBriefId] = useState<string>('')
  const [loadError, setLoadError] = useState<string>('')
  const [steerNotice, setSteerNotice] = useState<CallSteeredEvent | null>(null)
  const [transferCard, setTransferCard] = useState<CallTransferEvent | null>(null)
  const [acceptingTransfer, setAcceptingTransfer] = useState(false)
  const [activeEntryTags, setActiveEntryTags] = useState<{
    entryId: string
    tags: string[]
    addedTags: string[]
    candidateTags: string[]
  }>({ entryId: '', tags: [], addedTags: [], candidateTags: [] })
  const [tagDrawerTarget, setTagDrawerTarget] = useState<{
    entryId: string
    customerName?: string
    phone?: string
  } | null>(null)

  useEffect(() => {
    const ctrl = createSoftphoneController(
      (nextSeat) => setSeatState(nextSeat),
      (msg) => notify('音频设备变更', msg, 'info'),
      (offer) => {
        setIncomingCall(offer)
        if (offer && !offer.autoAnswered) {
          notify('新来电呼入', `主叫 ${offer.caller}`, 'info')
        }
      },
      (nextState) => setCallState(nextState),
    )
    softphoneRef.current = ctrl
    const unsub = ctrl.subscribeDevices((devs) => {
      if (devs.length > 0) {
        setHeadsets(devs.map((d, i) => d.label || `音频设备 ${i + 1}`))
      }
    })
    return () => {
      unsub()
      void ctrl.unregister().catch(() => {})
    }
  }, [setSeatState, setCallState, notify])

  useEffect(() => {
    const onSteered = (raw: unknown) => {
      const ev = parseSteeredEvent(raw)
      if (!ev) return
      setSteerNotice(ev)
      notify('实时话术指引', ev.directive, 'info')
    }
    const onTransfer = (raw: unknown) => {
      const ev = parseTransferEvent(raw)
      if (!ev) return
      setTransferCard(ev)
      setVoiceCallState('takeover')
      notify('协同转人工交接', ev.reason, 'info')
    }
    const onCallTagged = (raw: unknown) => {
      const rec = unwrapEventRecord(raw)
      if (!rec) return
      const payload = rec as unknown as CallTaggedEvent
      const eid = String(payload.entry_id ?? '').trim()
      if (!eid) return
      setActiveEntryTags((prev) => {
        if (prev.entryId && prev.entryId !== eid) return prev
        return {
          entryId: eid,
          tags: payload.tags ?? prev.tags,
          addedTags: payload.added_tags ?? prev.addedTags,
          candidateTags: payload.candidate_tags ?? prev.candidateTags,
        }
      })
    }

    const cleanups: Array<() => void> = []
    const onEvt = typeof window !== 'undefined' ? window.runtime?.EventsOn : undefined
    if (onEvt) {
      const offSteer = onEvt('call.steered', onSteered)
      const offTransfer = onEvt('call.transfer', onTransfer)
      const offTagged = onEvt('call.tagged', onCallTagged)
      if (offSteer) cleanups.push(offSteer)
      if (offTransfer) cleanups.push(offTransfer)
      if (offTagged) cleanups.push(offTagged)
    }

    if (typeof window !== 'undefined') {
      const handleSteerDom = (e: Event) => onSteered((e as CustomEvent).detail)
      const handleTransferDom = (e: Event) => onTransfer((e as CustomEvent).detail)
      const handleTaggedDom = (e: Event) => onCallTagged((e as CustomEvent).detail)
      for (const evtName of ['call.steered', 'tone:call.steered']) {
        window.addEventListener(evtName, handleSteerDom)
        cleanups.push(() => window.removeEventListener(evtName, handleSteerDom))
      }
      for (const evtName of ['call.transfer', 'tone:call.transfer']) {
        window.addEventListener(evtName, handleTransferDom)
        cleanups.push(() => window.removeEventListener(evtName, handleTransferDom))
      }
      for (const evtName of ['call.tagged', 'tone:call.tagged']) {
        window.addEventListener(evtName, handleTaggedDom)
        cleanups.push(() => window.removeEventListener(evtName, handleTaggedDom))
      }
    }

    return () => {
      for (const fn of cleanups) fn()
    }
  }, [notify, setVoiceCallState])

  useEffect(() => {
    let cancelled = false
    const loadData = async () => {
      try {
        setLoadError('')
        const [briefRes, schemaRes, routeRes] = await Promise.allSettled([
          apiFetch<{ items?: BriefItem[]; briefs?: BriefItem[] }>('GET', '/api/v1/briefs', undefined, true),
          apiFetch<{ items?: SchemaDef[]; schemas?: SchemaDef[] }>('GET', '/api/v1/schemas', undefined, true),
          apiFetch<{ items?: RouteItem[]; routes?: RouteItem[] }>('GET', '/api/v1/routes', undefined, true),
        ])
        if (cancelled) return
        if (briefRes.status === 'fulfilled') {
          const list = briefRes.value.items ?? briefRes.value.briefs ?? []
          setBriefs(list)
          if (list.length > 0) {
            setSelectedBriefId((prev) => prev || list[0].id)
          }
        } else {
          setLoadError(formatUserError(briefRes.reason, '加载待办简报失败，请稍后重试'))
        }
        if (schemaRes.status === 'fulfilled') {
          const list = schemaRes.value.schemas ?? schemaRes.value.items ?? []
          setSchemas(list)
          if (list.length > 0) {
            setSelectedSchemaId((prev) => prev || list[0].id)
          }
        }
        if (routeRes.status === 'fulfilled') {
          setRoutes(routeRes.value.routes ?? routeRes.value.items ?? [])
        }
      } catch (err) {
        if (!cancelled) {
          setLoadError(formatUserError(err, '初始化工作台数据失败，请稍后重试'))
        }
      }
    }
    void loadData()
    return () => {
      cancelled = true
    }
  }, [])

  const utterances = liveUtterances
  const activeCallId = utterances[0]?.callId ?? briefs.find((b) => b.id === selectedBriefId)?.callId ?? ''
  const isCallActive = callState === 'IN_CALL' || callState === 'RINGING'
  const phoneAuraState = useMemo(
    () =>
      derivePhoneAuraState({
        callState,
        voiceCallState,
        hasTransferPending: transferCard !== null,
        hasIncomingRinging: Boolean(incomingCall && !incomingCall.autoAnswered),
        audioLevels,
        utterances,
      }),
    [callState, voiceCallState, transferCard, incomingCall, audioLevels, utterances],
  )

  // Dynamically bind route_schema_id whenever activeCallId changes
  useEffect(() => {
    if (!activeCallId || schemas.length === 0) return
    let cancelled = false
    const resolveCallSchema = async () => {
      try {
        const callDetail = await apiFetch<{
          route_id?: string
          schema_id?: string
          route_schema_id?: string
          call?: { route_id?: string; schema_id?: string; route_schema_id?: string }
        }>('GET', `/api/v1/calls/${encodeURIComponent(activeCallId)}`, undefined, true)
        if (cancelled) return
        const directSchemaId =
          callDetail.route_schema_id ||
          callDetail.schema_id ||
          callDetail.call?.route_schema_id ||
          callDetail.call?.schema_id
        if (directSchemaId && schemas.some((s) => s.id === directSchemaId)) {
          setSelectedSchemaId(directSchemaId)
          return
        }
        const routeId = callDetail.route_id || callDetail.call?.route_id
        if (routeId) {
          const matchedRoute = routes.find((r) => r.id === routeId)
          if (matchedRoute?.schemaId && schemas.some((s) => s.id === matchedRoute.schemaId)) {
            setSelectedSchemaId(matchedRoute.schemaId)
          }
        }
      } catch {
        // Direct dial or transient lookup miss: keep user-selected schema from dropdown
      }
    }
    void resolveCallSchema()
    return () => {
      cancelled = true
    }
  }, [activeCallId, schemas, routes])

  const selectedSchema = useMemo(
    () => schemas.find((s) => s.id === selectedSchemaId) ?? schemas[0] ?? null,
    [schemas, selectedSchemaId],
  )

  useEffect(() => {
    const spec = extractPhoneSchemaFields(selectedSchema?.spec)
    if (spec.length === 0) {
      setRecords([])
      setActiveFieldKey('')
      return
    }
    setRecords((prev) => {
      const prevMap = new Map(prev.map((item) => [item.key, item]))
      return spec.map((f) => {
        const existing = prevMap.get(f.key)
        return {
          key: f.key,
          label: f.label,
          value: existing?.value ?? '',
          utteranceSeq: existing?.utteranceSeq,
          channel: existing?.channel,
          startMs: existing?.startMs,
          endMs: existing?.endMs,
          needEvidence: f.needEvidence,
        }
      })
    })
    setActiveFieldKey((prev) => (spec.some((f) => f.key === prev) ? prev : spec[0].key))
  }, [selectedSchema])

  const ch0Path = useMemo(() => {
    const amp = isCallActive ? 14 + audioLevels.ch0 * 18 : 3
    return `M0 32 Q 40 ${32 - amp}, 80 32 T 160 32 T 240 32 T 320 32 T 400 32`
  }, [isCallActive, audioLevels.ch0])

  const ch1Path = useMemo(() => {
    const amp = isCallActive ? 12 + audioLevels.ch1 * 20 : 3
    return `M0 78 Q 40 ${78 + amp}, 80 78 T 160 78 T 240 78 T 320 78 T 400 78`
  }, [isCallActive, audioLevels.ch1])

  const handlePresenceSelect = async (next: string | null) => {
    if (!next) return
    try {
      if (next === 'active_ready') {
        await softphoneRef.current?.register()
        notify('席位状态更新', '已完成动态话机凭证注册并就绪接听', 'success')
      } else if (next === 'offline') {
        await softphoneRef.current?.unregister()
      } else {
        setSeatState('offline')
      }
    } catch (err) {
      notify('席位切换失败', formatUserError(err, '无法获取软电话凭证，请稍后重试'), 'error')
    }
  }

  const bindEvidenceFromUtterance = (u: UtteranceItem) => {
    if (u.channel !== 1) {
      notify('证据绑定受限', '证据核验锁仅允许绑定客户原声语句', 'error')
      return
    }
    if (!activeFieldKey) return
    setRecords((prev) =>
      prev.map((f) =>
        f.key === activeFieldKey
          ? { ...f, utteranceSeq: u.seq, channel: 1, startMs: u.startMs, endMs: u.endMs }
          : f,
      ),
    )
    notify('已绑定客户原声证据', `字段已锚定至第 ${u.seq} 条客户发言`, 'success')
  }

  const saveRecordAction = async () => {
    if (!activeCallId) {
      notify('暂无关联通话', '请在接入通话或选中简报后再提交采集记录', 'error')
      return
    }
    if (!selectedSchema) {
      notify('请选择采集表单', '请先在下方选择一条真实业务采集表单后再保存', 'error')
      return
    }
    const missing = records.find((r) => r.needEvidence && r.channel !== 1)
    if (missing) {
      notify('缺少客户原声证据', `请先点选左侧字幕中的客户原声为「${missing.label}」绑定证据锚点`, 'error')
      return
    }
    const primary = records.find((r) => r.channel === 1) ?? records[0]
    const matchedUtt = utterances.find((u) => u.seq === primary?.utteranceSeq) ?? utterances.find((u) => u.channel === 1)
    const payload = Object.fromEntries(records.map((r) => [r.key, r.value]))
    try {
      await apiFetch(
        'POST',
        `/api/v1/calls/${encodeURIComponent(activeCallId)}/record`,
        {
          schema_id: selectedSchema.id,
          schema_code: selectedSchema.code || selectedSchema.id,
          payload,
          data: payload,
          channel: 1,
          utterance_seq: matchedUtt?.seq ?? primary?.utteranceSeq ?? 1,
          start_ms: matchedUtt?.startMs ?? primary?.startMs ?? 0,
          end_ms: matchedUtt?.endMs ?? primary?.endMs ?? 0,
          quote: matchedUtt?.text ?? '',
          evidence: records
            .filter((r) => r.utteranceSeq !== undefined)
            .map((r) => ({
              field: r.key,
              utterance_seq: r.utteranceSeq,
              quote: utterances.find((u) => u.seq === r.utteranceSeq)?.text ?? r.value,
            })),
        },
        true,
      )
      notify('采集记录已入库', '已通过客户原声证据核验', 'success')
    } catch (err) {
      notify('采集记录保存失败', formatUserError(err, '采集记录核验未通过，请确认已绑定客户原声'), 'error')
    }
  }

  const claimAndDialBrief = async () => {
    const brief = briefs.find((b) => b.id === selectedBriefId)
    if (!brief) return
    setActiveBriefId(brief.id)
    try {
      await apiFetch('POST', `/api/v1/briefs/${encodeURIComponent(brief.id)}/claim`, {}, true)
      await softphoneRef.current?.dial(brief.phone)
      setCallState('IN_CALL')
      setBriefs((prev) =>
        prev.map((b) =>
          b.id === brief.id ? { ...b, claimedBy: '当前专席', claimedUntil: '五分钟锁' } : b,
        ),
      )
      notify('简报领单并已发起回拨', `正在连接 ${brief.entryLabel}`, 'success')
    } catch (err) {
      notify('领单失败', formatUserError(err, '该回访单可能已被其他专席认领'), 'error')
    }
  }

  const acceptTransferHandoff = async () => {
    if (!transferCard || acceptingTransfer) return
    setAcceptingTransfer(true)
    try {
      if (incomingCall && !incomingCall.autoAnswered) {
        await softphoneRef.current?.answerIncoming()
        setIncomingCall(null)
      }
      if (transferCard.call_id) {
        await apiFetch('POST', `/api/v1/calls/${encodeURIComponent(transferCard.call_id)}/claim`, {}, true)
      }
      setCallState('IN_CALL')
      setVoiceCallState('takeover')
      setTransferCard(null)
      notify('已接管当前通话', transferCard.customer_name || transferCard.caller || '已切入人工专席会话', 'success')
    } catch (err) {
      notify('接管通话失败', formatUserError(err, '当前通话已结束或已被其他专席接管'), 'error')
    } finally {
      setAcceptingTransfer(false)
    }
  }

  const handleWallTakeover = async (call: LiveCallItem) => {
    try {
      await apiFetch('POST', `/api/v1/calls/${encodeURIComponent(call.call_id)}/claim`, {}, true)
      if (incomingCall && !incomingCall.autoAnswered) {
        await softphoneRef.current?.answerIncoming()
        setIncomingCall(null)
      }
      setCallState('IN_CALL')
      setVoiceCallState('takeover')
      notify('已抢单接管通话', `${call.customer_name || call.phone} 已切换至本机耳麦`, 'success')
    } catch (err) {
      notify('耳麦抢单接管失败', formatUserError(err, '当前通话已结束或已被其他专席接管'), 'error')
    }
  }

  const activeBrief = briefs.find((b) => b.id === selectedBriefId) ?? briefs[0]
  const activeCallMeta = activeCallId ? activeCalls[activeCallId] : undefined
  const activeEntryId =
    activeCallMeta?.entry_id ||
    activeBrief?.entryId ||
    (activeBrief as unknown as { entry_id?: string } | undefined)?.entry_id ||
    ''
  const activeCustomerName =
    activeCallMeta?.customer_name ||
    activeBrief?.customer_name ||
    activeBrief?.entry_name ||
    activeBrief?.entryLabel ||
    ''
  const activeCustomerPhone = activeCallMeta?.phone || activeBrief?.phone || dialQuery

  useEffect(() => {
    if (!activeEntryId) {
      setActiveEntryTags({ entryId: '', tags: [], addedTags: [], candidateTags: [] })
      return
    }
    let cancelled = false
    void getEntryTags(activeEntryId)
      .then((res) => {
        if (!cancelled) {
          setActiveEntryTags({
            entryId: activeEntryId,
            tags: res.tags,
            addedTags: activeCallMeta?.added_tags ?? [],
            candidateTags: activeCallMeta?.candidate_tags ?? [],
          })
        }
      })
      .catch(() => {
        if (!cancelled) {
          setActiveEntryTags({
            entryId: activeEntryId,
            tags: activeCallMeta?.tags ?? [],
            addedTags: activeCallMeta?.added_tags ?? [],
            candidateTags: activeCallMeta?.candidate_tags ?? [],
          })
        }
      })
    return () => {
      cancelled = true
    }
  }, [activeEntryId, activeCallMeta?.tags, activeCallMeta?.added_tags, activeCallMeta?.candidate_tags])

  const displayPhoneTags =
    activeEntryTags.entryId === activeEntryId && activeEntryTags.tags.length > 0
      ? activeEntryTags.tags
      : activeCallMeta?.tags ?? []
  const displayPhoneAddedTags =
    activeEntryTags.entryId === activeEntryId && activeEntryTags.addedTags.length > 0
      ? activeEntryTags.addedTags
      : activeCallMeta?.added_tags ?? []
  const displayPhoneCandidateTags =
    activeEntryTags.entryId === activeEntryId && activeEntryTags.candidateTags.length > 0
      ? activeEntryTags.candidateTags
      : activeCallMeta?.candidate_tags ?? []

  return (
    <div data-testid="page-p2" className="space-y-4">
      <LiveWall onTakeover={handleWallTakeover} />
      <PipelineStrip />
      <div className="grid grid-cols-12 gap-4">
      <section className="col-span-3 flex flex-col gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
        {dueReminders.length > 0 && (
          <div data-testid="due-reminders-panel" className="space-y-1.5 rounded-xl border border-amber-400/40 bg-amber-500/15 p-2.5 text-xs">
            <div className="font-semibold text-amber-200">到点待回访提醒（{dueReminders.length}）</div>
            {dueReminders.slice(0, 3).map((r) => (
              <div key={r.brief_id} className="space-y-1 rounded-lg bg-white/[0.04] p-2">
                <div className="font-medium text-white">{r.title || r.phone || r.brief_id}</div>
                {r.latest_note && <div className="text-[11px] text-[#c4c4c4]">{r.latest_note}</div>}
                <div className="flex gap-1.5 pt-1">
                  {r.phone && (
                    <button
                      type="button"
                      onClick={async () => {
                        try {
                          await softphoneRef.current?.dial(r.phone!)
                          setCallState('IN_CALL')
                          setVoiceCallState('live')
                          dismissReminder(r.brief_id)
                        } catch (err) {
                          notify('回拨失败', formatUserError(err, '软电话尚未就绪，请先切换为示闲状态'), 'error')
                        }
                      }}
                      className="rounded bg-[#81ff07] px-2 py-0.5 text-[11px] text-black font-semibold"
                    >
                      一键直拨
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={async () => {
                      const nextAt = new Date(Date.now() + 15 * 60_000).toISOString()
                      try {
                        await apiFetch(
                          'POST',
                          `/api/v1/briefs/${encodeURIComponent(r.brief_id)}/followup`,
                          { note: '延后十五分钟再回访', remind_at: nextAt, status: 'scheduled' },
                          true,
                        )
                        dismissReminder(r.brief_id)
                        notify('已延后十五分钟', r.title || r.brief_id, 'info')
                      } catch (err) {
                        notify('延后失败', formatUserError(err, '预约延后请求未通过，请稍后重试'), 'error')
                      }
                    }}
                    className="rounded border border-white/[0.16] px-2 py-0.5 text-[11px] text-white/85"
                  >
                    延后一刻钟
                  </button>
                  <button
                    type="button"
                    onClick={() => dismissReminder(r.brief_id)}
                    className="rounded border border-white/[0.09] px-2 py-0.5 text-[11px] text-[#9b9b9b]"
                  >
                    忽略
                  </button>
                </div>
              </div>
            ))}
          </div>
        )}

        <div className="flex items-center justify-between">
          <h1 className="text-sm font-semibold text-white">通话控制</h1>
          <span className="text-[11px] text-[#9b9b9b]">
            {seatState === 'standby_queued' ? '满席候补中' : '动态凭证保活'}
          </span>
        </div>

        {incomingCall && !incomingCall.autoAnswered && (
          <div className="space-y-2 rounded-xl border border-emerald-400/40 bg-emerald-500/15 p-3 text-xs">
            <div className="font-semibold text-emerald-200">呼入来电：{incomingCall.caller}</div>
            <div className="flex gap-2">
              <button
                type="button"
                onClick={async () => {
                  try {
                    await softphoneRef.current?.answerIncoming()
                    setCallState('IN_CALL')
                    setVoiceCallState('live')
                    setIncomingCall(null)
                  } catch (err) {
                    notify('接听失败', formatUserError(err, '来电接听失败，请检查耳麦设备后重试'), 'error')
                  }
                }}
                className="flex-1 rounded-lg bg-emerald-600 py-1.5 font-medium text-white hover:bg-emerald-500"
              >
                接听
              </button>
              <button
                type="button"
                onClick={async () => {
                  await softphoneRef.current?.rejectIncoming()
                  setIncomingCall(null)
                }}
                className="flex-1 rounded-lg border border-rose-400/40 bg-rose-500/20 py-1.5 font-medium text-rose-200 hover:bg-rose-500/30"
              >
                拒接
              </button>
            </div>
          </div>
        )}

        <GlassSelect
          label="坐席工作状态"
          value={seatState === 'active_ready' ? 'active_ready' : 'offline'}
          onValueChange={handlePresenceSelect}
          options={[
            { value: 'active_ready', label: '示闲接单（占并发席位）' },
            { value: 'offline', label: '示忙或离线' },
          ]}
          className="w-full"
        />

        <Field className="flex flex-col gap-1.5">
          <FieldLabel className="text-xs text-[#c4c4c4]">排队检索或直拨号码</FieldLabel>
          <div className="flex gap-2">
            <input
              aria-label="排队检索或直拨号码"
              value={dialQuery}
              onChange={(e) => setDialQuery(e.target.value)}
              className="h-10 min-w-0 flex-1 rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 text-sm text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
            />
            <button
              type="button"
              disabled={seatState === 'standby_queued'}
              onClick={async () => {
                if (!dialQuery.trim()) return
                try {
                  await softphoneRef.current?.dial(dialQuery.trim())
                  setCallState('IN_CALL')
                  setVoiceCallState('live')
                } catch (err) {
                  notify('发起外呼失败', formatUserError(err, '软电话未就绪，请先切换为示闲状态'), 'error')
                }
              }}
              className="h-10 rounded-xl bg-[#81ff07] px-3 text-xs font-medium text-black font-semibold hover:brightness-105 disabled:opacity-40"
            >
              呼出
            </button>
          </div>
        </Field>

        <GlassButtonGroup size="md" className="w-full justify-between">
          <GlassButtonGroupItem
            onClick={() => {
              const next = softphoneRef.current?.toggleMute() ?? !muted
              setMuted(next)
            }}
          >
            {muted ? '取消静音' : '静音'}
          </GlassButtonGroupItem>
          <GlassButtonGroupItem
            onClick={() => {
              const next = softphoneRef.current?.toggleHold() ?? !held
              setHeld(next)
            }}
          >
            {held ? '恢复' : '保持'}
          </GlassButtonGroupItem>
          <GlassButtonGroupItem onClick={() => softphoneRef.current?.sendDtmf('1')}>
            拨号 1
          </GlassButtonGroupItem>
          <GlassButtonGroupItem
            onClick={async () => {
              try {
                await softphoneRef.current?.hangup()
                setCallState('IDLE')
                setVoiceCallState('standby')
              } catch (err) {
                notify('挂断失败', formatUserError(err, '当前通话挂断未完成，请重试'), 'error')
              }
            }}
          >
            挂断
          </GlassButtonGroupItem>
        </GlassButtonGroup>

        <div className="space-y-3 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-3">
          <SliderField
            label="耳麦增益"
            value={gain}
            min={0}
            max={100}
            onValueChange={(v) => {
              setGain(v)
              softphoneRef.current?.setGain(v)
            }}
          />
          <SwitchField label="轻量视图" checked={liteMode} onCheckedChange={setLiteMode} />
          <div className="text-[11px] text-[#9b9b9b]">耳麦通道：{headsets[0]}</div>
        </div>

        <button
          type="button"
          disabled={!activeCallId}
          onClick={() => {
            if (!activeCallId) return
            openModal({
              kind: 'redline',
              alert: {
                callId: activeCallId,
                caller: activeBrief?.phone ?? dialQuery,
                entryLabel: activeBrief?.entryLabel ?? '重点来电',
                keyword: '立即人工处理',
                guardCode: 'G-URGENT-01',
                recentUtterances: utterances,
                receivedAtMs: Date.now(),
              },
            })
          }}
          className="rounded-xl border border-rose-500/30 bg-rose-500/10 py-2 text-xs text-rose-200 hover:bg-rose-500/20 disabled:opacity-40"
        >
          紧急来电转接
        </button>
      </section>

      <section
        data-testid="phone-active-panel"
        className="relative col-span-5 flex flex-col gap-3 overflow-hidden rounded-2xl border border-white/[0.09] bg-[#171717] p-4"
      >
        <ToneAura
          scope="panel"
          state={phoneAuraState}
          liteMode={liteMode || fallbackActive}
        />
        <div className="flex items-center justify-between gap-2">
          <h2 className="text-sm font-semibold text-white">通话实时声波与双轨字幕</h2>
          <div className="flex items-center gap-2">
            <span
              data-testid="voice-status-pill"
              className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${VOICE_STATE_META[voiceCallState].pillClass}`}
            >
              <span className={`size-1.5 rounded-full ${VOICE_STATE_META[voiceCallState].dotClass}`} />
              {VOICE_STATE_META[voiceCallState].label}
            </span>
            <span className="text-xs text-[#9b9b9b]">
              {isCallActive ? '通话中（已暂停空闲锁屏）' : '空闲待机'}
            </span>
          </div>
        </div>

        {(activeEntryId ||
          displayPhoneTags.length > 0 ||
          displayPhoneAddedTags.length > 0 ||
          displayPhoneCandidateTags.length > 0) && (
          <div
            data-testid="phone-customer-tags-bar"
            className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-white/[0.09] bg-white/[0.03] px-3 py-2 text-xs"
          >
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="text-[11px] text-[#9b9b9b]">客户标签</span>
              {displayPhoneTags.length > 0 ||
              displayPhoneAddedTags.length > 0 ||
              displayPhoneCandidateTags.length > 0 ? (
                <CustomerTagBadges
                  tags={displayPhoneTags}
                  addedTags={displayPhoneAddedTags}
                  candidateTags={displayPhoneCandidateTags}
                  onTagClick={
                    activeEntryId
                      ? () =>
                          setTagDrawerTarget({
                            entryId: activeEntryId,
                            customerName: activeCustomerName,
                            phone: activeCustomerPhone,
                          })
                      : undefined
                  }
                />
              ) : (
                <span className="text-[11px] text-[#737373]">暂无标签</span>
              )}
            </div>
            {activeEntryId && (
              <button
                type="button"
                onClick={() =>
                  setTagDrawerTarget({
                    entryId: activeEntryId,
                    customerName: activeCustomerName,
                    phone: activeCustomerPhone,
                  })
                }
                className="rounded-lg border border-sky-400/35 bg-[#81ff07]/10 px-2 py-0.5 text-[11px] font-medium text-[#c4c4c4] hover:brightness-105/20"
              >
                查看标签记录
              </button>
            )}
          </div>
        )}

        {transferCard && (
          <div
            data-testid="call-transfer-card"
            className="space-y-2 rounded-xl border border-amber-400/50 bg-amber-500/15 p-3 text-xs"
          >
            <div className="flex items-center justify-between gap-2">
              <span className="font-semibold text-amber-200">协同转人工交接摘要</span>
              <span className="rounded-full border border-amber-300/40 bg-amber-500/20 px-2 py-0.5 text-[10px] font-medium text-amber-100">
                {transferModeLabel(transferCard.mode)}
              </span>
            </div>
            <div className="space-y-1 text-white">
              <div>
                来电客户：
                <span className="font-medium text-white">
                  {transferCard.customer_name || transferCard.caller || '当前在途来电'}
                </span>
                {transferCard.target ? <span className="ml-2 text-[#c4c4c4]">目标席位：{transferCard.target}</span> : null}
              </div>
              <div>转接原因：{transferCard.reason}</div>
              {transferCard.summary && <div className="text-white/85">通话摘要：{transferCard.summary}</div>}
            </div>
            <div className="flex items-center gap-2 pt-1">
              <button
                type="button"
                disabled={acceptingTransfer}
                onClick={() => void acceptTransferHandoff()}
                className="rounded-lg bg-emerald-600 px-3 py-1.5 font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
              >
                {acceptingTransfer ? '正在接管' : '立即接管通话'}
              </button>
              <button
                type="button"
                onClick={() => setTransferCard(null)}
                className="rounded-lg border border-white/[0.16] bg-white/[0.04] px-3 py-1.5 text-white/85 hover:bg-white/[0.1]"
              >
                收起
              </button>
            </div>
          </div>
        )}

        {steerNotice && (
          <div
            data-testid="call-steer-banner"
            className="flex items-start justify-between gap-3 rounded-xl border border-sky-400/45 bg-[#81ff07]/10 p-3 text-xs"
          >
            <div className="space-y-1">
              <div className="flex items-center gap-2">
                <span className="font-semibold text-[#c4c4c4]">实时话术指引</span>
                <span className="rounded-full border border-sky-300/35 bg-[#81ff07]/10 px-2 py-0.5 text-[10px] text-black font-semibold">
                  {steerNotice.speak_now ? '立即播报' : '下轮生效'}
                </span>
              </div>
              <div className="text-white">{steerNotice.directive}</div>
            </div>
            <button
              type="button"
              onClick={() => setSteerNotice(null)}
              className="shrink-0 rounded-lg border border-white/[0.16] bg-white/[0.05] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.12]"
            >
              知道了
            </button>
          </div>
        )}

        <GlassCard live={isCallActive} blur={2} tint={0.45} className="h-32 rounded-2xl p-3">
          <div className="flex items-center justify-between text-[11px] text-[#c4c4c4]">
            <span className="text-[#81ff07]">己方语音轨</span>
            <span className="text-amber-300">客户原声轨</span>
          </div>
          <svg viewBox="0 0 400 96" className="h-24 w-full" role="img" aria-label="双轨实时声波">
            <path d={ch0Path} fill="none" stroke="#38bdf8" strokeWidth="2.2" />
            <path d={ch1Path} fill="none" stroke="#f59e0b" strokeWidth="2.2" />
          </svg>
        </GlassCard>

        <div className="flex-1 space-y-2 overflow-y-auto rounded-xl border border-white/[0.09] bg-white/[0.04] p-3">
          {utterances.length === 0 ? (
            <div className="flex h-full items-center justify-center text-xs text-[#9b9b9b]">
              等待实时通话接入后自动呈现双轨字幕
            </div>
          ) : (
            utterances.map((u) => (
              <button
                key={`${u.callId}-${u.seq}`}
                type="button"
                onClick={() => bindEvidenceFromUtterance(u)}
                className={`w-full rounded-xl border p-2.5 text-left text-xs transition-colors ${
                  u.channel === 1
                    ? 'border-amber-500/30 bg-amber-500/10 hover:bg-amber-500/20'
                    : 'border-white/[0.09] bg-white/[0.03]'
                }`}
              >
                <div className="mb-1 flex items-center justify-between text-[11px]">
                  <span className={u.channel === 1 ? 'font-semibold text-amber-300' : 'text-[#81ff07]'}>
                    #{u.seq} {u.speaker}（{u.channel === 1 ? '客户原声' : '己方语音'}）
                  </span>
                  <span className="tabular-nums text-[#9b9b9b]">
                    {u.startMs}ms - {u.endMs}ms
                  </span>
                </div>
                <div className="text-white">{u.text}</div>
              </button>
            ))
          )}
        </div>
      </section>

      <section className="col-span-4 flex flex-col gap-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4">
        <div className="flex items-center justify-between rounded-xl border border-white/[0.09] bg-white/[0.04] px-3 py-2 text-xs">
          <span>
            声纹门锁：
            <strong className={gateState === 'locked' ? 'ml-1 text-amber-300' : 'ml-1 text-emerald-300'}>
              {gateState === 'locked'
                ? '锁定待声纹核验'
                : gateState === 'verified'
                  ? '声纹已核验'
                  : '人工核身已解锁'}
            </strong>
          </span>
          {gateState === 'locked' && activeCallId && (
            <button
              type="button"
              onClick={() => {
                const lastCustomerUtt = [...utterances].reverse().find((u) => u.channel === 1)
                openModal({
                  kind: 'voice_unlock',
                  callId: activeCallId,
                  utteranceSeq: lastCustomerUtt?.seq ?? 1,
                  onUnlocked: () => {
                    setGateState('manual_unlocked')
                    setProtectedMeta('已完成人工辅助核身，受保护详情已解锁')
                  },
                })
              }}
              className="rounded-full bg-amber-600 px-2.5 py-1 text-[11px] font-medium text-white"
            >
              人工核身解锁
            </button>
          )}
        </div>

        {gateState !== 'locked' && protectedMeta && (
          <div className="rounded-xl border border-emerald-500/30 bg-emerald-500/10 p-2.5 text-xs text-emerald-200">
            {protectedMeta}
          </div>
        )}

        <div className="flex gap-2">
          <button
            type="button"
            onClick={() => setRightTab('records')}
            className={`flex-1 rounded-lg py-1.5 text-xs font-medium ${
              rightTab === 'records' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.04] text-[#c4c4c4]'
            }`}
          >
            结构化伴随补证
          </button>
          <button
            type="button"
            onClick={() => setRightTab('briefs')}
            className={`flex-1 rounded-lg py-1.5 text-xs font-medium ${
              rightTab === 'briefs' ? 'bg-[#81ff07] font-semibold text-black' : 'bg-white/[0.04] text-[#c4c4c4]'
            }`}
          >
            风险简报待办（{briefs.filter((b) => !b.resolved).length}）
          </button>
        </div>

        {rightTab === 'records' ? (
          <div className="flex flex-1 flex-col justify-between gap-3">
            <div className="space-y-2.5">
              <Field className="flex flex-col gap-1 text-xs">
                <FieldLabel className="text-[#c4c4c4]">当前采集表单（随通话路由自动绑定）</FieldLabel>
                <select
                  aria-label="选择当前采集表单"
                  value={selectedSchemaId}
                  onChange={(e) => setSelectedSchemaId(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-white"
                >
                  {schemas.length === 0 ? (
                    <option value="">暂无已发布采集表单</option>
                  ) : (
                    schemas.map((s) => (
                      <option key={s.id} value={s.id}>
                        {s.title || s.name || s.code || s.id}
                      </option>
                    ))
                  )}
                </select>
              </Field>

              {records.length === 0 ? (
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-3 text-xs text-[#9b9b9b]">
                  暂无待填采集字段，可先在「排班与采集表单」中发布采集表单
                </div>
              ) : (
                records.map((rec) => (
                  <div
                    key={rec.key}
                    onClick={() => setActiveFieldKey(rec.key)}
                    className={`rounded-xl border p-3 text-xs ${
                      activeFieldKey === rec.key
                        ? 'border-sky-400/60 bg-[#81ff07]/10'
                        : 'border-white/[0.09] bg-white/[0.03]'
                    }`}
                  >
                    <div className="mb-1.5 flex items-center justify-between">
                      <span className="font-medium text-white/85">{rec.label}</span>
                      <span className={rec.channel === 1 ? 'text-emerald-300' : 'text-amber-300'}>
                        {rec.channel === 1 ? `已锚定客户原声 #${rec.utteranceSeq}` : '点击左侧客户语句绑定证据'}
                      </span>
                    </div>
                    <input
                      aria-label={rec.label}
                      value={rec.value}
                      onChange={(e) =>
                        setRecords((prev) =>
                          prev.map((item) =>
                            item.key === rec.key ? { ...item, value: e.target.value } : item,
                          ),
                        )
                      }
                      className="h-9 w-full rounded-lg border border-white/[0.09] bg-[#0a0a0a]/90 px-2.5 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                    />
                  </div>
                ))
              )}
            </div>

            <div className="flex justify-end">
              <GlassActionButton
                size="md"
                material="tinted"
                className="bg-emerald-600 text-white"
                pendingLabel="核验入库中"
                successLabel="已保存"
                resetAfter={1200}
                onAction={saveRecordAction}
              >
                保存采集记录
              </GlassActionButton>
            </div>
          </div>
        ) : (
          <div className="flex flex-1 flex-col justify-between gap-3">
            <div className="space-y-2 overflow-y-auto">
              {briefs.length === 0 ? (
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-3 text-xs text-[#9b9b9b]">
                  {loadError || '当前暂无待回拨的风险简报'}
                </div>
              ) : (
                briefs.map((b) => {
                  const briefEntryId =
                    b.entryId || (b as unknown as { entry_id?: string }).entry_id || ''
                  const briefCustomerName = b.customer_name || b.entry_name || b.entryLabel || b.phone
                  return (
                    <div
                      key={b.id}
                      role="button"
                      tabIndex={0}
                      onClick={() => {
                        setSelectedBriefId(b.id)
                        setActiveBriefId(b.id)
                      }}
                      onKeyDown={(e) => {
                        if (e.key === 'Enter' || e.key === ' ') {
                          e.preventDefault()
                          setSelectedBriefId(b.id)
                          setActiveBriefId(b.id)
                        }
                      }}
                      className={`flex w-full cursor-pointer gap-2.5 rounded-xl border p-2.5 text-left text-xs ${
                        selectedBriefId === b.id
                          ? 'border-sky-400/60 bg-[#81ff07]/10'
                          : 'border-white/[0.09] bg-white/[0.03]'
                      }`}
                    >
                      <span
                        className={`w-1 shrink-0 rounded-full ${
                          b.risk === 'critical'
                            ? 'bg-rose-500'
                            : b.risk === 'high'
                              ? 'bg-amber-400'
                              : 'bg-sky-400'
                        }`}
                      />
                      <div className="min-w-0 flex-1 space-y-1">
                        <div className="flex items-center justify-between gap-1.5 font-medium text-white">
                          <span className="truncate">{briefCustomerName}</span>
                          <div className="flex shrink-0 items-center gap-1.5">
                            {b.auto_callback && b.status === 'scheduled' && (
                              <span className="rounded-full border border-emerald-400/40 bg-emerald-500/15 px-1.5 py-0.5 text-[10px] text-emerald-200">
                                到点自动回拨
                              </span>
                            )}
                            <span className="text-[11px] text-[#9b9b9b]">{b.claimedUntil ?? briefRiskLabel(b.risk)}</span>
                          </div>
                        </div>
                        <p className="line-clamp-2 text-[11px] text-[#c4c4c4]">{b.summary}</p>
                        {briefEntryId && (
                          <div className="flex justify-end pt-0.5">
                            <button
                              type="button"
                              onClick={(e) => {
                                e.stopPropagation()
                                setTagDrawerTarget({
                                  entryId: briefEntryId,
                                  customerName: briefCustomerName,
                                  phone: b.phone,
                                })
                              }}
                              className="text-[10px] text-[#81ff07] hover:underline"
                            >
                              查看标签记录
                            </button>
                          </div>
                        )}
                      </div>
                    </div>
                  )
                })
              )}
            </div>

            <Field className="flex flex-col gap-1">
              <FieldLabel className="text-xs text-[#c4c4c4]">回拨跟进备注（锁屏自动加密暂存）</FieldLabel>
              <textarea
                aria-label="回拨跟进备注"
                rows={2}
                maxLength={2048}
                value={draftText}
                onChange={(e) => setDraftText(e.target.value)}
                className="rounded-xl border border-white/[0.09] bg-white/[0.04] p-2.5 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
              />
            </Field>

            <div className="flex items-center justify-between gap-2">
              <button
                type="button"
                disabled={!activeBrief}
                onClick={async () => {
                  if (!activeBrief) return
                  try {
                    await apiFetch('POST', `/api/v1/briefs/${encodeURIComponent(activeBrief.id)}/resolve`, { note: draftText }, true)
                    setBriefs((prev) =>
                      prev.map((item) => (item.id === activeBrief.id ? { ...item, resolved: true } : item)),
                    )
                    setDraftText('')
                    notify('简报已归档办结', activeBrief.entryLabel, 'success')
                  } catch (err) {
                    notify('归档办结失败', formatUserError(err, '简报归档操作未通过，请稍后重试'), 'error')
                  }
                }}
                className="h-10 rounded-full border border-white/[0.16] bg-white/[0.04] px-3.5 text-xs text-white/85 hover:bg-white/[0.1] disabled:opacity-40"
              >
                归档办结
              </button>
              <GlassActionButton
                size="md"
                material="tinted"
                className="bg-[#81ff07] font-semibold text-black"
                pendingLabel="领单呼出中"
                successLabel="已呼出"
                resetAfter={1200}
                onAction={claimAndDialBrief}
              >
                领单回拨
              </GlassActionButton>
            </div>
          </div>
        )}
      </section>
      </div>

      {tagDrawerTarget && (
        <CustomerTagsDrawer
          entryId={tagDrawerTarget.entryId}
          customerName={tagDrawerTarget.customerName}
          phone={tagDrawerTarget.phone}
          onClose={() => setTagDrawerTarget(null)}
          onUpdated={(updated) => {
            if (updated.entry_id === activeEntryId) {
              setActiveEntryTags((prev) => ({
                ...prev,
                entryId: updated.entry_id,
                tags: updated.tags,
              }))
            }
          }}
        />
      )}
    </div>
  )
}
