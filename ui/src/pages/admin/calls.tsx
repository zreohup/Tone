import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useEffect, useMemo, useRef, useState } from 'react'
import { SliderField } from '../../components/controls-gate'
import { GlassActionButton } from '../../components/liquid-glass/glass-action-button'
import { GlassButtonGroup, GlassButtonGroupItem } from '../../components/liquid-glass/glass-button-group'
import { GlassSearch } from '../../components/liquid-glass/glass-search'
import { GlassSelect } from '../../components/liquid-glass/glass-select'
import type { TrackSoloMode } from '../../lib/audio-player'
import { apiFetch } from '../../lib/bridge'
import { useAppStore } from '../../lib/store'
import type { AuditItem, BatchItem, CallItem } from '../../lib/types'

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
}

interface RecordLedgerRow {
  id: string
  call_id: string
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
  title?: string
  phone?: string
  status?: string
  outcome_tag?: string
  latest_note?: string
  remind_at?: string
  auto_callback?: boolean
  notes_log?: BriefNoteItem[]
}

export function CallsPage() {
  const { player, openModal, notify } = useAppStore()
  const [stats, setStats] = useState<CallStatsSummary | null>(null)
  const [batches, setBatches] = useState<BatchItem[]>([])
  const [calls, setCalls] = useState<CallItem[]>([])
  const [recordsList, setRecordsList] = useState<RecordLedgerRow[]>([])
  const [briefsList, setBriefsList] = useState<BriefTimelineRow[]>([])
  const [audits, setAudits] = useState<AuditItem[]>([])
  const [selectedCallId, setSelectedCallId] = useState('')
  const [viewMode, setViewMode] = useState<'qa' | 'records' | 'briefs' | 'audits'>('qa')
  const [query, setQuery] = useState('')
  const [solo, setSolo] = useState<TrackSoloMode>('both')
  const [posMs, setPosMs] = useState(0)
  const [playing, setPlaying] = useState(false)
  const [sealReport, setSealReport] = useState<string>('vox.seal.v2 校验就绪')
  const [loadError, setLoadError] = useState('')

  // Real batch builder inputs
  const [batchName, setBatchName] = useState('')
  const [batchSource, setBatchSource] = useState<'manual' | 'entries' | 'briefs'>('manual')
  const [batchNumbers, setBatchNumbers] = useState('')

  // Multi-round followup inputs
  const [selectedBriefId, setSelectedBriefId] = useState('')
  const [followupNote, setFollowupNote] = useState('')
  const [followupOutcome, setFollowupOutcome] = useState('high')
  const [followupRemindAt, setFollowupRemindAt] = useState('')
  const [followupAutoCb, setFollowupAutoCb] = useState(false)

  const canvasRef = useRef<HTMLCanvasElement | null>(null)

  useEffect(() => {
    player.setOnTick((ms) => setPosMs(ms))
    return () => player.setOnTick(undefined)
  }, [player])

  useEffect(() => {
    let cancelled = false
    const load = async () => {
      setLoadError('')
      try {
        const [statRes, batRes, callRes, recRes, brfRes, audRes] = await Promise.allSettled([
          apiFetch<CallStatsSummary>('GET', '/api/v1/calls/stats?days=7', undefined, true),
          apiFetch<{ items?: BatchItem[]; batches?: BatchItem[] }>('GET', '/api/v1/batches', undefined, true),
          apiFetch<{ items?: CallItem[]; calls?: CallItem[] }>('GET', '/api/v1/calls', undefined, true),
          apiFetch<{ items?: RecordLedgerRow[]; records?: RecordLedgerRow[] }>('GET', '/api/v1/records', undefined, true),
          apiFetch<{ items?: BriefTimelineRow[]; briefs?: BriefTimelineRow[] }>('GET', '/api/v1/briefs', undefined, true),
          apiFetch<{ items?: AuditItem[]; audits?: AuditItem[] }>('GET', '/api/v1/audits', undefined, true),
        ])
        if (cancelled) return
        if (statRes.status === 'fulfilled') setStats(statRes.value)
        if (batRes.status === 'fulfilled') setBatches(batRes.value.batches ?? batRes.value.items ?? [])
        if (callRes.status === 'fulfilled') {
          const list = callRes.value.calls ?? callRes.value.items ?? []
          setCalls(list)
          if (list.length > 0) setSelectedCallId((prev) => prev || list[0].id)
        } else {
          setLoadError(callRes.reason instanceof Error ? callRes.reason.message : '话单列表加载失败')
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
      } catch (err) {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : '加载外呼与质检数据失败')
        }
      }
    }
    void load()
    return () => {
      cancelled = true
    }
  }, [])

  const selectedCall = useMemo(
    () => calls.find((c) => c.id === selectedCallId) ?? calls[0] ?? null,
    [calls, selectedCallId],
  )

  const selectedBrief = useMemo(
    () => briefsList.find((b) => b.id === selectedBriefId) ?? briefsList[0] ?? null,
    [briefsList, selectedBriefId],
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
    notify('已跳转客户右声道原声', `区间 ${startMs}ms - ${endMs}ms（Ch1 独奏）`, 'info')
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
    try {
      const targets = batchNumbers
        .split(/[\s,;]+/)
        .map((s) => s.trim())
        .filter(Boolean)
      const res = await apiFetch<{ batch_id?: string; queued?: number }>(
        'POST',
        '/api/v1/batches',
        {
          name: batchName.trim() || `外呼批次 ${new Date().toISOString().slice(0, 10)}`,
          route_id: 'rte_01',
          source: batchSource,
          targets,
          numbers_text: batchNumbers,
        },
        true,
      )
      setBatchName('')
      setBatchNumbers('')
      notify('外呼批次已创建', `入队 ${res.queued ?? targets.length} 条目标号码`, 'success')
    } catch (err) {
      notify('批次创建失败', err instanceof Error ? err.message : '请核对合规签名或号码格式', 'error')
    }
  }

  const exportRecords = async (format: 'csv' | 'json') => {
    try {
      if (format === 'json') {
        const data = await apiFetch<{ records?: RecordLedgerRow[] }>('GET', '/api/v1/records/export?format=json', undefined, true)
        const blob = new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' })
        const url = URL.createObjectURL(blob)
        const a = document.createElement('a')
        a.href = url
        a.download = `vox-records-${Date.now()}.json`
        a.click()
        URL.revokeObjectURL(url)
      } else {
        window.open('/api/v1/records/export?format=csv', '_blank', 'noopener')
      }
      notify('线索导出已触发', `格式 ${format.toUpperCase()}`, 'success')
    } catch (err) {
      notify('导出失败', err instanceof Error ? err.message : '请求失败', 'error')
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
      notify('追加跟进失败', err instanceof Error ? err.message : '请求被拒绝', 'error')
    }
  }

  return (
    <div data-testid="page-p4-5" className="space-y-4">
      <div className="flex h-12 items-center justify-between gap-3">
        <div className="flex items-center gap-2">
          <h1 className="text-base font-semibold text-white">统计大盘、外呼与质检</h1>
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
                items: calls.map((c) => ({ value: c.id, label: `${c.callee} (${c.durationSec}s)` })),
              },
            ]}
            onAction={(item) => setSelectedCallId(item.value)}
            className="w-60"
          />

          <GlassSelect
            label="工作视图切换"
            value={viewMode}
            onValueChange={(v) => setViewMode((v as 'qa' | 'records' | 'briefs' | 'audits') ?? 'qa')}
            options={[
              { value: 'qa', label: '双轨波形质检台' },
              { value: 'records', label: '跨通话线索与导出' },
              { value: 'briefs', label: '多轮跟进时间轴' },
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
          ['近7日总通话', String(stats?.total_calls ?? stats?.total ?? calls.length), 'text-white'],
          ['呼入与外呼', `${stats?.inbound_calls ?? stats?.inbound ?? 0} · ${stats?.outbound_calls ?? stats?.outbound ?? 0}`, 'text-sky-300'],
          ['接通率', `${Math.round((stats?.answer_rate ?? 0) * 100)}%`, 'text-emerald-300'],
          ['AI 独立解决率', `${Math.round((stats?.ai_auto_rate ?? 0) * 100)}%`, 'text-emerald-200'],
          ['转人工与拦截', `${Math.round((stats?.takeover_rate ?? 0) * 100)}% · ${Math.round((stats?.guard_rate ?? stats?.guard_intercept_rate ?? 0) * 100)}%`, 'text-amber-300'],
          ['线索与待跟进', `${stats?.record_count ?? stats?.record_cnt ?? recordsList.length} · ${stats?.open_brief_count ?? stats?.open_brief_cnt ?? briefsList.length}`, 'text-sky-200'],
        ].map(([lbl, val, cls]) => (
          <div key={lbl} className="rounded-xl border border-white/10 bg-[#0d1424] p-3">
            <div className="text-[11px] text-slate-400">{lbl}</div>
            <div className={`mt-1 tabular-nums text-base font-semibold ${cls}`}>{val}</div>
          </div>
        ))}
      </section>

      {/* Batch Builder + Active Batches */}
      <section className="space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
        <div className="grid grid-cols-1 gap-3 md:grid-cols-12">
          <Field className="flex flex-col gap-1 md:col-span-3">
            <FieldLabel className="text-slate-300">外呼批次名称</FieldLabel>
            <input
              aria-label="外呼批次名称"
              value={batchName}
              onChange={(e) => setBatchName(e.target.value)}
              className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
            />
          </Field>
          <Field className="flex flex-col gap-1 md:col-span-3">
            <FieldLabel className="text-slate-300">目标名单来源</FieldLabel>
            <select
              aria-label="目标名单来源"
              value={batchSource}
              onChange={(e) => setBatchSource(e.target.value as 'manual' | 'entries' | 'briefs')}
              className="h-9 rounded-lg border border-white/10 bg-slate-950 px-3 text-white"
            >
              <option value="manual">粘贴号码列表</option>
              <option value="entries">客户档案库筛选</option>
              <option value="briefs">待回访简报队列</option>
            </select>
          </Field>
          <Field className="flex flex-col gap-1 md:col-span-6">
            <FieldLabel className="text-slate-300">目标号码或筛选条件（逗号或换行分隔）</FieldLabel>
            <input
              aria-label="目标号码列表"
              value={batchNumbers}
              onChange={(e) => setBatchNumbers(e.target.value)}
              className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 font-mono text-white outline-none focus:border-sky-400"
            />
          </Field>
        </div>

        {batches.length === 0 ? (
          <div className="text-slate-400">暂无运行中的外呼批次</div>
        ) : (
          batches.map((b) => (
            <div key={b.id} className="space-y-2 border-t border-white/10 pt-2">
              <div className="flex items-center justify-between">
                <div className="font-semibold text-white">
                  {b.name} · 清洗剔除：重复 {b.filteredDuplicates} · 退订 {b.filteredOptOut} · 静默 {b.filteredQuiet}
                </div>
                <button
                  type="button"
                  onClick={() =>
                    openModal({
                      kind: 'confirm_slide',
                      title: `急停外呼批次 ${b.name}`,
                      description: '确认后立即停止全部新出局 INVITE 呼叫。',
                      confirmLabel: '向右滑动确认全批次急停',
                      danger: true,
                      onConfirm: async () => {
                        await apiFetch('POST', `/api/v1/batches/${b.id}/abort`, {}, true)
                        setBatches((prev) => prev.map((x) => (x.id === b.id ? { ...x, status: 'aborted' } : x)))
                        notify('外呼批次已急停', '已停止全部新出局 INVITE 呼叫', 'success')
                      },
                    })
                  }
                  className="rounded-lg bg-rose-600 px-3 py-1 font-medium text-white"
                >
                  全批次急停
                </button>
              </div>
              <div className="grid grid-cols-6 gap-2 text-center">
                {[
                  ['总数', b.total],
                  ['待呼', b.queued],
                  ['早媒探测', b.earlyMediaProbe],
                  ['接通对话', b.connected],
                  ['右声道确认', b.confirmed],
                  ['转人工或回拨', b.escalated],
                ].map(([lbl, cnt]) => (
                  <div key={String(lbl)} className="rounded-xl border border-white/10 bg-slate-950/60 p-2">
                    <div className="text-slate-400">{lbl}</div>
                    <div className="mt-0.5 tabular-nums text-sm font-semibold text-white">{cnt}</div>
                  </div>
                ))}
              </div>
            </div>
          ))
        )}
      </section>

      {viewMode === 'qa' && (
        <div className="grid grid-cols-12 gap-4">
          <section className="col-span-7 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            <div className="flex items-center justify-between text-xs">
              <span className="font-semibold text-white">
                通话波形{selectedCall ? `（${selectedCall.callee}）` : ''}
              </span>
              <span className="font-mono text-emerald-300">{selectedCall?.watermarkPayload ?? '未选中通话'}</span>
            </div>

            <canvas
              ref={canvasRef}
              width={640}
              height={120}
              aria-label="双声道 2D 波形图"
              className="h-30 w-full rounded-xl border border-white/10"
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
                  独奏左轨 Ch0
                </GlassButtonGroupItem>
                <GlassButtonGroupItem
                  onClick={() => {
                    setSolo('ch1')
                    player.setSoloMode('ch1')
                  }}
                >
                  独奏右轨 Ch1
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
                        ? 'vox.seal.v2 逐秒哈希链验证通过 · 51-bit BCH 水印完好'
                        : `司法验真异常：${res.reason ?? '检测到哈希链断点'}`,
                    )
                    notify(
                      res.valid ? '司法离线验真通过' : '司法验真告警',
                      res.valid ? '零篡改、零合成混入' : res.reason ?? '检测到篡改',
                      res.valid ? 'success' : 'error',
                    )
                  } catch (err) {
                    notify('验真请求失败', err instanceof Error ? err.message : '请求失败', 'error')
                  }
                }}
                className="h-9 rounded-full border border-emerald-400/40 bg-emerald-500/15 px-3 text-xs text-emerald-200 disabled:opacity-40"
              >
                司法验真
              </button>
            </div>
            <div className="text-[11px] text-slate-400">{sealReport}</div>
          </section>

          <section className="col-span-5 space-y-2.5 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
            <div className="flex items-center justify-between">
              <h2 className="font-semibold text-white">采集记录与原声定位</h2>
              <button
                type="button"
                disabled={!selectedCall}
                onClick={() => {
                  if (!selectedCall) return
                  openModal({
                    kind: 'confirm_slide',
                    title: '导出司法存证包',
                    description: '包含原始 8kHz 双声道 WAV、.seal.json 与验真报告，强制写入不可篡改审计台账。',
                    confirmLabel: '向右滑动复核导出',
                    onConfirm: async () => {
                      try {
                        await apiFetch('GET', `/api/v1/calls/${selectedCall.id}/export-evidence`, undefined, true)
                        notify('存证包已导出', '已记入高敏审计台账', 'success')
                      } catch (err) {
                        notify('存证导出失败', err instanceof Error ? err.message : '权限不足', 'error')
                        throw err
                      }
                    },
                  })
                }}
                className="rounded-lg border border-white/15 bg-white/[0.04] px-2.5 py-1 text-slate-200 hover:bg-white/[0.1] disabled:opacity-40"
              >
                导出存证
              </button>
            </div>

            {!selectedCall || selectedCall.records.length === 0 ? (
              <div className="rounded-xl border border-white/10 bg-white/[0.02] p-4 text-slate-400">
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
                    <div className="text-slate-300">{rec.label}</div>
                    <div className="mt-0.5 text-sm font-semibold text-white">{rec.value}</div>
                  </div>
                  <span className="tabular-nums font-mono text-[11px] text-amber-300">
                    Ch1 [{rec.startMs}ms, {rec.endMs}ms]
                  </span>
                </button>
              ))
            )}
          </section>
        </div>
      )}

      {viewMode === 'records' && (
        <section className="space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs">
          <div className="flex items-center justify-between">
            <h2 className="font-semibold text-white">跨通话右声道证据线索台账（{recordsList.length}）</h2>
            <div className="flex gap-2">
              <button
                type="button"
                onClick={() => void exportRecords('csv')}
                className="rounded-lg border border-sky-400/40 bg-sky-500/15 px-3 py-1 text-sky-200 hover:bg-sky-500/25"
              >
                导出 CSV
              </button>
              <button
                type="button"
                onClick={() => void exportRecords('json')}
                className="rounded-lg border border-white/15 bg-white/[0.06] px-3 py-1 text-slate-200 hover:bg-white/[0.12]"
              >
                导出 JSON
              </button>
            </div>
          </div>

          <table className="w-full text-left">
            <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
              <tr className="h-9">
                <th className="px-3">记录 ID</th>
                <th className="px-3">关联通话</th>
                <th className="px-3">意向等级</th>
                <th className="px-3">状态</th>
                <th className="px-3">提取摘要</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {recordsList.length === 0 ? (
                <tr>
                  <td colSpan={5} className="px-3 py-8 text-center text-slate-400">
                    暂无跨通话提取线索
                  </td>
                </tr>
              ) : (
                recordsList.map((r) => (
                  <tr
                    key={r.id}
                    onClick={() => {
                      if (r.call_id) {
                        setSelectedCallId(r.call_id)
                        setViewMode('qa')
                      }
                    }}
                    className="h-9 cursor-pointer hover:bg-white/[0.03]"
                  >
                    <td className="px-3 font-mono text-sky-300">{r.id}</td>
                    <td className="px-3 font-mono text-slate-300">{r.call_id}</td>
                    <td className="px-3 text-amber-300">{r.intent}</td>
                    <td className="px-3 text-emerald-300">{r.status}</td>
                    <td className="max-w-xs truncate px-3 font-mono text-slate-300">
                      {r.data ? JSON.stringify(r.data) : '-'}
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </section>
      )}

      {viewMode === 'briefs' && (
        <div className="grid grid-cols-12 gap-4 text-xs">
          <section className="col-span-5 space-y-2 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            <h2 className="font-semibold text-white">待办与预约回访单（{briefsList.length}）</h2>
            {briefsList.length === 0 ? (
              <div className="rounded-xl border border-white/10 bg-white/[0.02] p-4 text-slate-400">
                暂无待跟进回访单
              </div>
            ) : (
              briefsList.map((b) => (
                <button
                  key={b.id}
                  type="button"
                  onClick={() => setSelectedBriefId(b.id)}
                  className={`w-full rounded-xl border p-3 text-left ${
                    selectedBrief?.id === b.id
                      ? 'border-sky-400/50 bg-sky-500/10'
                      : 'border-white/10 bg-white/[0.03]'
                  }`}
                >
                  <div className="flex items-center justify-between font-medium text-white">
                    <span>{b.title || b.phone || b.id}</span>
                    <span className="text-[11px] text-amber-300">{b.status || 'open'}</span>
                  </div>
                  <div className="mt-1 truncate text-slate-300">{b.latest_note || '暂无跟进备注'}</div>
                  {b.remind_at && (
                    <div className="mt-1 font-mono text-[11px] text-sky-300">预约提醒：{b.remind_at}</div>
                  )}
                </button>
              ))
            )}
          </section>

          <section className="col-span-7 space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4">
            <h2 className="font-semibold text-white">多轮跟进时间轴与到期预约</h2>
            {selectedBrief ? (
              <>
                <div className="max-h-48 space-y-2 overflow-y-auto rounded-xl border border-white/10 bg-slate-950/60 p-3">
                  {(selectedBrief.notes_log ?? []).length === 0 ? (
                    <div className="text-slate-400">暂无历史跟进记录，提交后将按时间顺序追加</div>
                  ) : (
                    (selectedBrief.notes_log ?? []).map((item, idx) => (
                      <div key={idx} className="rounded-lg border border-white/10 bg-white/[0.03] p-2">
                        <div className="flex items-center justify-between text-[11px] text-slate-400">
                          <span>{item.actor || '坐席'} · {item.outcome_tag || '跟进'}</span>
                          <span className="font-mono">{item.at || '-'}</span>
                        </div>
                        <div className="mt-1 text-slate-100">{item.note}</div>
                      </div>
                    ))
                  )}
                </div>

                <div className="grid grid-cols-2 gap-3">
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-slate-300">意向与结果标签</FieldLabel>
                    <select
                      aria-label="意向与结果标签"
                      value={followupOutcome}
                      onChange={(e) => setFollowupOutcome(e.target.value)}
                      className="h-9 rounded-lg border border-white/10 bg-slate-950 px-3 text-white"
                    >
                      <option value="high">高意向待推进</option>
                      <option value="medium">常规跟进中</option>
                      <option value="low">暂缓观察</option>
                      <option value="rejected">明确拒绝</option>
                    </select>
                  </Field>
                  <Field className="flex flex-col gap-1">
                    <FieldLabel className="text-slate-300">下次到点提醒时间（选填）</FieldLabel>
                    <input
                      aria-label="下次到点提醒时间"
                      type="datetime-local"
                      value={followupRemindAt}
                      onChange={(e) => setFollowupRemindAt(e.target.value)}
                      className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-white outline-none focus:border-sky-400"
                    />
                  </Field>
                </div>

                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-slate-300">追加跟进备注</FieldLabel>
                  <textarea
                    aria-label="追加跟进备注"
                    rows={2}
                    value={followupNote}
                    onChange={(e) => setFollowupNote(e.target.value)}
                    className="rounded-lg border border-white/10 bg-white/[0.04] p-2.5 text-white outline-none focus:border-sky-400"
                  />
                </Field>

                <div className="flex items-center justify-between">
                  <label className="inline-flex cursor-pointer items-center gap-2 text-slate-300">
                    <input
                      type="checkbox"
                      aria-label="到点自动入队 AI 回拨"
                      checked={followupAutoCb}
                      onChange={(e) => setFollowupAutoCb(e.target.checked)}
                      className="size-4 accent-sky-500"
                    />
                    <span>到点自动入队 AI 回拨</span>
                  </label>
                  <button
                    type="button"
                    onClick={() => void submitFollowup()}
                    className="h-9 rounded-full bg-sky-600 px-4 font-medium text-white hover:bg-sky-500"
                  >
                    追加跟进记录
                  </button>
                </div>
              </>
            ) : (
              <div className="text-slate-400">选中左侧跟进单后可查看完整多轮时间轴</div>
            )}
          </section>
        </div>
      )}

      {viewMode === 'audits' && (
        <section className="overflow-hidden rounded-2xl border border-white/10 bg-[#0d1424]">
          <table className="w-full text-left text-xs">
            <thead className="border-b border-white/10 bg-slate-950/60 text-slate-400">
              <tr className="h-9">
                <th className="px-3">序号</th>
                <th className="px-3">操作员</th>
                <th className="px-3">动作</th>
                <th className="px-3">认证因子</th>
                <th className="px-3">摘要</th>
                <th className="px-3">哈希链</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-white/5">
              {audits.length === 0 ? (
                <tr>
                  <td colSpan={6} className="px-3 py-8 text-center text-slate-400">
                    暂无审计日志记录
                  </td>
                </tr>
              ) : (
                audits
                  .filter((a) => !query || a.summary.includes(query) || a.actor.includes(query))
                  .map((a) => (
                    <tr key={a.id} className="h-9">
                      <td className="px-3 tabular-nums text-slate-400">{a.seq}</td>
                      <td className="px-3 text-white">{a.actor}</td>
                      <td className="px-3 font-mono text-sky-300">{a.action}</td>
                      <td className="px-3 text-emerald-300">{a.authFactor}</td>
                      <td className="px-3 text-slate-200">{a.summary}</td>
                      <td className="px-3 font-mono text-slate-400">{a.rowHash}</td>
                    </tr>
                  ))
              )}
            </tbody>
          </table>
        </section>
      )}
    </div>
  )
}
