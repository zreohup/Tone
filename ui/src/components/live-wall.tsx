import { Field, FieldLabel } from '@ui-sdk/react/field'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useGlassEnv } from './controls-env'
import { ToneAura, type ToneAuraState } from './tone-aura'
import { formatUserError } from '../err/biz-err'
import {
  getQueuesLive,
  pauseQueue,
  resumeQueue,
  steerLiveCall,
  transferLiveCall,
} from '../lib/depts-api'
import { useAppStore } from '../lib/store'
import type { DeptQueueStat, LiveCallItem, TrunkLiveStat, UtteranceItem } from '../lib/types'

export interface LiveWallProps {
  onTakeover?: (call: LiveCallItem) => void | Promise<void>
  pollMs?: number
}

type WallFilter = 'all' | 'inbound' | 'outbound' | 'attention'

type LiveCallWithMode = LiveCallItem & {
  engine_mode?: string
  voice_mode?: string
  speech_mode?: string
  engineMode?: string
  voiceMode?: string
}

interface VoiceChainBadge {
  label: string
  className: string
}

function resolveVoiceChainBadge(call: LiveCallItem | null | undefined): VoiceChainBadge | null {
  if (!call) return null
  const ext = call as LiveCallWithMode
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
        className: 'border-sky-400/40 bg-sky-500/15 text-sky-200',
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

function deriveLiveCallAuraState(
  call: LiveCallItem | null,
  utterances: UtteranceItem[],
): ToneAuraState {
  if (!call) return 'idle'
  if (call.needs_attention || (call.guard_hits ?? 0) > 0) return 'attention'
  const last = utterances.length > 0 ? utterances[utterances.length - 1] : undefined
  if (last?.channel === 0) return 'speaking'
  return 'listening'
}

function formatDuration(totalSec: number): string {
  const safe = Math.max(0, Math.floor(totalSec))
  const mm = String(Math.floor(safe / 60)).padStart(2, '0')
  const ss = String(safe % 60).padStart(2, '0')
  return `${mm}:${ss}`
}

function mergeCallUtterances(
  callId: string,
  snapList?: UtteranceItem[],
  liveList?: UtteranceItem[],
): UtteranceItem[] {
  const merged: UtteranceItem[] = []
  const seen = new Set<string>()
  for (const list of [snapList ?? [], liveList ?? []]) {
    for (const item of list) {
      const itemCallId = item.callId || (item as unknown as { call_id?: string }).call_id || callId
      if (itemCallId !== callId) continue
      const key = `${item.seq}:${item.channel}:${item.text}`
      if (seen.has(key)) continue
      seen.add(key)
      merged.push({ ...item, callId })
    }
  }
  return merged.sort((a, b) => a.seq - b.seq)
}

function computeElapsedSec(call: LiveCallItem, nowMs: number, baseMs: number): number {
  if (call.started_at) {
    const parsed = Date.parse(call.started_at)
    if (Number.isFinite(parsed)) {
      return Math.max(0, Math.floor((nowMs - parsed) / 1000))
    }
  }
  const delta = Math.max(0, Math.floor((nowMs - baseMs) / 1000))
  return Math.max(0, (call.duration_sec || 0) + delta)
}

export function LiveWall({ onTakeover, pollMs = 5000 }: LiveWallProps) {
  const { activeCalls, callUtterances, notify } = useAppStore()
  const { liteMode, fallbackActive } = useGlassEnv()
  const [trunks, setTrunks] = useState<TrunkLiveStat[]>([])
  const [queues, setQueues] = useState<DeptQueueStat[]>([])
  const [snapCalls, setSnapCalls] = useState<LiveCallItem[]>([])
  const [snapBaseMs, setSnapBaseMs] = useState<number>(() => Date.now())
  const [nowMs, setNowMs] = useState<number>(() => Date.now())
  const [loading, setLoading] = useState(false)
  const [loadError, setLoadError] = useState('')
  const [busyQueueKey, setBusyQueueKey] = useState('')
  const [filter, setFilter] = useState<WallFilter>('all')
  const [selectedCallId, setSelectedCallId] = useState('')

  const [directiveText, setDirectiveText] = useState('')
  const [speakNow, setSpeakNow] = useState(false)
  const [steering, setSteering] = useState(false)

  const [transferMode, setTransferMode] = useState<'seat' | 'duty_phone'>('seat')
  const [transferReason, setTransferReason] = useState('')
  const [transferTarget, setTransferTarget] = useState('')
  const [transferring, setTransferring] = useState(false)
  const [takingOver, setTakingOver] = useState(false)

  const mountedRef = useRef(true)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  const fetchSnapshot = useCallback(async (silent = false) => {
    if (!mountedRef.current) return
    if (!silent) setLoading(true)
    try {
      const snap = await getQueuesLive()
      if (!mountedRef.current) return
      setTrunks(snap.trunks)
      setQueues(snap.queues)
      setSnapCalls(snap.active_calls)
      setSnapBaseMs(Date.now())
      setLoadError('')
    } catch (err) {
      if (mountedRef.current && !silent) {
        setLoadError(formatUserError(err, '实时队列与并发通话快照加载失败，请稍后重试'))
      }
    } finally {
      if (mountedRef.current && !silent) setLoading(false)
    }
  }, [])

  useEffect(() => {
    void fetchSnapshot(false)
    if (pollMs <= 0) return
    const timer = setInterval(() => {
      void fetchSnapshot(true)
    }, pollMs)
    return () => clearInterval(timer)
  }, [fetchSnapshot, pollMs])

  useEffect(() => {
    const timer = setInterval(() => setNowMs(Date.now()), 1000)
    return () => clearInterval(timer)
  }, [])

  const mergedCalls = useMemo(() => {
    const byId = new Map<string, LiveCallItem>()
    for (const c of snapCalls) {
      if (!c.call_id) continue
      byId.set(c.call_id, c)
    }
    for (const [cid, live] of Object.entries(activeCalls)) {
      const prev = byId.get(cid)
      byId.set(cid, {
        ...(prev ?? {}),
        ...live,
        call_id: cid,
        direction: live.direction || prev?.direction || 'inbound',
        dept_id: live.dept_id || prev?.dept_id,
        dept_name: live.dept_name || prev?.dept_name,
        seat_name: live.seat_name || prev?.seat_name,
        customer_name: live.customer_name || prev?.customer_name,
        phone: live.phone || prev?.phone || '',
        purpose: live.purpose || prev?.purpose,
        started_at: live.started_at || prev?.started_at,
        duration_sec: live.duration_sec || prev?.duration_sec || 0,
        guard_hits: live.guard_hits ?? prev?.guard_hits,
        needs_attention: live.needs_attention ?? prev?.needs_attention,
        last_utterances: mergeCallUtterances(cid, prev?.last_utterances, callUtterances[cid] ?? live.last_utterances),
      })
    }
    for (const [cid, item] of byId.entries()) {
      const liveList = callUtterances[cid]
      if (liveList && liveList.length > 0) {
        byId.set(cid, {
          ...item,
          last_utterances: mergeCallUtterances(cid, item.last_utterances, liveList),
        })
      }
    }
    return Array.from(byId.values())
  }, [snapCalls, activeCalls, callUtterances])

  const counts = useMemo(() => {
    let inbound = 0
    let outbound = 0
    let attention = 0
    for (const c of mergedCalls) {
      if (c.direction === 'inbound') inbound += 1
      else outbound += 1
      if (c.needs_attention || (c.guard_hits ?? 0) > 0) attention += 1
    }
    return { all: mergedCalls.length, inbound, outbound, attention }
  }, [mergedCalls])

  const filteredCalls = useMemo(() => {
    return mergedCalls.filter((c) => {
      if (filter === 'inbound') return c.direction === 'inbound'
      if (filter === 'outbound') return c.direction === 'outbound'
      if (filter === 'attention') return Boolean(c.needs_attention || (c.guard_hits ?? 0) > 0)
      return true
    })
  }, [mergedCalls, filter])

  const selectedCall = useMemo(
    () => mergedCalls.find((c) => c.call_id === selectedCallId) ?? null,
    [mergedCalls, selectedCallId],
  )

  const selectedUtterances = useMemo(() => {
    if (!selectedCall) return []
    return mergeCallUtterances(
      selectedCall.call_id,
      selectedCall.last_utterances,
      callUtterances[selectedCall.call_id],
    )
  }, [selectedCall, callUtterances])

  const drawerAuraState = useMemo(
    () => deriveLiveCallAuraState(selectedCall, selectedUtterances),
    [selectedCall, selectedUtterances],
  )

  const selectedChainBadge = useMemo(
    () => resolveVoiceChainBadge(selectedCall),
    [selectedCall],
  )

  const handleToggleQueue = async (q: DeptQueueStat) => {
    setBusyQueueKey(q.queue_key)
    try {
      if (q.paused) {
        await resumeQueue(q.queue_key)
        setQueues((prev) =>
          prev.map((item) => (item.queue_key === q.queue_key ? { ...item, paused: false } : item)),
        )
        notify('队列已恢复', `${q.dept_name || q.dept_id || q.queue_key} 已恢复并发外呼调度`, 'success')
      } else {
        await pauseQueue(q.queue_key)
        setQueues((prev) =>
          prev.map((item) => (item.queue_key === q.queue_key ? { ...item, paused: true } : item)),
        )
        notify('队列已暂停', `${q.dept_name || q.dept_id || q.queue_key} 待拨号源已暂缓出队`, 'info')
      }
      await fetchSnapshot(true)
    } catch (err) {
      notify(
        q.paused ? '恢复队列失败' : '暂停队列失败',
        formatUserError(err, '队列状态更新未通过，请稍后重试'),
        'error',
      )
    } finally {
      if (mountedRef.current) setBusyQueueKey('')
    }
  }

  const handleSteer = async () => {
    if (!selectedCall) return
    const text = directiveText.trim()
    if (!text) {
      notify('请输入实时话术指引', '请填写需要当班专员立刻执行的补充说明', 'error')
      return
    }
    setSteering(true)
    try {
      await steerLiveCall(selectedCall.call_id, text, speakNow)
      setDirectiveText('')
      notify('话术指引已下发', speakNow ? '已指令当班专员立即口播补充说明' : '已注入下一轮对话上下文', 'success')
    } catch (err) {
      notify('下发话术指引失败', formatUserError(err, '当前通话可能已结束，请刷新实况后重试'), 'error')
    } finally {
      if (mountedRef.current) setSteering(false)
    }
  }

  const handleTransfer = async () => {
    if (!selectedCall) return
    const reason = transferReason.trim() || '主管从实况墙发起人工转接'
    setTransferring(true)
    try {
      await transferLiveCall(
        selectedCall.call_id,
        transferMode,
        reason,
        transferMode === 'duty_phone' ? transferTarget.trim() : undefined,
      )
      setTransferReason('')
      setTransferTarget('')
      notify(
        '转接指令已发送',
        transferMode === 'duty_phone' ? '正在将当前通话桥接至值班专线' : '已通知在线人工专席准备接管',
        'success',
      )
    } catch (err) {
      notify('发起转接失败', formatUserError(err, '转接请求未通过，请核对目标设置后重试'), 'error')
    } finally {
      if (mountedRef.current) setTransferring(false)
    }
  }

  const handleTakeover = async () => {
    if (!selectedCall || !onTakeover) return
    setTakingOver(true)
    try {
      await onTakeover(selectedCall)
    } catch (err) {
      notify('耳麦抢单接管失败', formatUserError(err, '无法接入当前通话，请确认软电话已示闲'), 'error')
    } finally {
      if (mountedRef.current) setTakingOver(false)
    }
  }

  return (
    <section
      data-testid="live-wall"
      className="space-y-3 rounded-2xl border border-white/10 bg-[#0d1424] p-4 text-xs"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <h2 className="text-sm font-semibold text-white">多队列并发在途实况墙</h2>
          <span className="rounded-full border border-emerald-400/30 bg-emerald-500/10 px-2 py-0.5 text-[11px] text-emerald-200">
            在途 {counts.all} 路
          </span>
        </div>
        <button
          type="button"
          onClick={() => void fetchSnapshot(false)}
          disabled={loading}
          className="rounded-lg border border-white/15 bg-white/[0.04] px-2.5 py-1 text-[11px] text-slate-200 hover:bg-white/[0.1] disabled:opacity-50"
        >
          {loading ? '刷新中...' : '刷新实况'}
        </button>
      </div>

      {loadError && (
        <div className="rounded-xl border border-rose-500/30 bg-rose-500/10 px-3 py-2 text-rose-200">
          {loadError}
        </div>
      )}

      {/* Trunk bidirectional lane occupancy bars */}
      <div className="space-y-2">
        <div className="text-[11px] font-medium text-slate-300">外线中继双向车道占用</div>
        {trunks.length === 0 ? (
          <div className="rounded-xl border border-white/10 bg-white/[0.02] px-3 py-2 text-[11px] text-slate-400">
            暂无在线外线中继统计
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-2 md:grid-cols-2">
            {trunks.map((t) => {
              const max = Math.max(1, t.max_lines)
              const inPct = Math.min(100, Math.round((t.inbound_active / max) * 100))
              const outPct = Math.min(100 - inPct, Math.round((t.outbound_active / max) * 100))
              const resvPct = Math.min(100, Math.round((t.inbound_resv / max) * 100))
              return (
                <div
                  key={t.trunk_id}
                  data-testid={`trunk-lane-${t.trunk_id}`}
                  className="space-y-1.5 rounded-xl border border-white/10 bg-slate-950/50 p-2.5"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="font-medium text-white">{t.name || t.trunk_id}</span>
                    <span className="tabular-nums text-[11px] text-slate-300">
                      总计 {t.max_lines} 线 · 呼入保底 {t.inbound_resv} 线 · 呼入 {t.inbound_active} · 外呼 {t.outbound_active}
                    </span>
                  </div>
                  <div className="relative h-2 w-full overflow-hidden rounded-full bg-white/10">
                    <div
                      className="absolute inset-y-0 left-0 bg-emerald-400 transition-all"
                      style={{ width: `${inPct}%` }}
                    />
                    <div
                      className="absolute inset-y-0 bg-sky-400 transition-all"
                      style={{ left: `${inPct}%`, width: `${outPct}%` }}
                    />
                    {resvPct > 0 && (
                      <div
                        aria-label="呼入保底线位"
                        className="absolute inset-y-0 border-r-2 border-amber-300/90"
                        style={{ width: `${resvPct}%` }}
                      />
                    )}
                  </div>
                </div>
              )
            })}
          </div>
        )}
      </div>

      {/* Per-department queue control pills */}
      <div className="space-y-2">
        <div className="text-[11px] font-medium text-slate-300">部门队列实时水位与调度控制</div>
        {queues.length === 0 ? (
          <div className="rounded-xl border border-white/10 bg-white/[0.02] px-3 py-2 text-[11px] text-slate-400">
            暂无活跃部门队列
          </div>
        ) : (
          <div className="flex flex-wrap gap-2">
            {queues.map((q) => {
              const busy = busyQueueKey === q.queue_key
              return (
                <div
                  key={q.queue_key}
                  data-testid={`queue-pill-${q.queue_key}`}
                  className={`flex flex-wrap items-center gap-2 rounded-xl border px-3 py-1.5 ${
                    q.paused
                      ? 'border-amber-400/40 bg-amber-500/10'
                      : 'border-white/10 bg-white/[0.03]'
                  }`}
                >
                  <span
                    className={`size-2 rounded-full ${q.paused ? 'bg-amber-400' : 'bg-emerald-400'}`}
                  />
                  <span className="font-medium text-white">
                    {q.dept_name || q.dept_id || q.queue_key}
                  </span>
                  <span className="tabular-nums text-[11px] text-slate-300">
                    呼入 {q.inbound_active} · 外呼 {q.outbound_active} · 排队 {q.outbound_queued}
                  </span>
                  {q.paused && (
                    <span className="rounded-full border border-amber-300/40 bg-amber-500/20 px-1.5 py-0.5 text-[10px] text-amber-200">
                      已暂停
                    </span>
                  )}
                  <button
                    type="button"
                    disabled={busy}
                    onClick={() => void handleToggleQueue(q)}
                    className={`rounded-lg px-2 py-0.5 text-[11px] font-medium transition disabled:opacity-50 ${
                      q.paused
                        ? 'bg-emerald-600 text-white hover:bg-emerald-500'
                        : 'border border-amber-400/40 bg-amber-500/15 text-amber-200 hover:bg-amber-500/25'
                    }`}
                  >
                    {q.paused ? '恢复队列' : '暂停队列'}
                  </button>
                </div>
              )
            })}
          </div>
        )}
      </div>

      {/* Filter tabs */}
      <div className="flex flex-wrap items-center gap-1.5 border-t border-white/10 pt-3">
        {(
          [
            ['all', `全部（${counts.all}）`],
            ['inbound', `呼入接听中（${counts.inbound}）`],
            ['outbound', `外呼通话中（${counts.outbound}）`],
            ['attention', `需关注（${counts.attention}）`],
          ] as Array<[WallFilter, string]>
        ).map(([key, label]) => (
          <button
            key={key}
            type="button"
            onClick={() => setFilter(key)}
            className={`rounded-full px-3 py-1 text-[11px] font-medium transition ${
              filter === key
                ? 'bg-sky-600 text-white'
                : 'border border-white/10 bg-white/[0.03] text-slate-300 hover:bg-white/[0.08]'
            }`}
          >
            {label}
          </button>
        ))}
      </div>

      {/* Concurrent live call cards + side detail drawer */}
      <div className={selectedCall ? 'grid grid-cols-1 gap-3 lg:grid-cols-12' : ''}>
        <div className={selectedCall ? 'lg:col-span-7' : ''}>
          {filteredCalls.length === 0 ? (
            <div className="rounded-xl border border-white/10 bg-white/[0.02] p-4 text-center text-slate-400">
              当前筛选条件下暂无在途并发通话
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-2.5 md:grid-cols-2">
              {filteredCalls.map((call) => {
                const isSelected = selectedCallId === call.call_id
                const attention = Boolean(call.needs_attention || (call.guard_hits ?? 0) > 0)
                const utts = mergeCallUtterances(
                  call.call_id,
                  call.last_utterances,
                  callUtterances[call.call_id],
                )
                const latestTwo = utts.slice(-2)
                const elapsed = computeElapsedSec(call, nowMs, snapBaseMs)
                const chainBadge = resolveVoiceChainBadge(call)

                return (
                  <button
                    key={call.call_id}
                    type="button"
                    data-testid={`live-call-card-${call.call_id}`}
                    onClick={() => setSelectedCallId(call.call_id)}
                    className={`flex flex-col gap-2 rounded-xl border p-3 text-left transition ${
                      isSelected
                        ? 'border-sky-400/70 bg-sky-500/15'
                        : attention
                          ? 'border-amber-400/50 bg-amber-500/10 hover:bg-amber-500/15'
                          : 'border-white/10 bg-white/[0.03] hover:bg-white/[0.06]'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-1.5">
                        <span
                          className={`rounded-full px-2 py-0.5 text-[10px] font-medium ${
                            call.direction === 'inbound'
                              ? 'border border-emerald-400/40 bg-emerald-500/15 text-emerald-200'
                              : 'border border-sky-400/40 bg-sky-500/15 text-sky-200'
                          }`}
                        >
                          {call.direction === 'inbound' ? '呼入' : '外呼'}
                        </span>
                        <span className="truncate font-medium text-white">
                          {call.dept_name || '默认总台'} · {call.seat_name || '当班专员'}
                        </span>
                      </div>
                      <div className="flex shrink-0 items-center gap-1.5">
                        {chainBadge && (
                          <span
                            data-testid={`live-call-chain-${call.call_id}`}
                            className={`rounded-full border px-1.5 py-0.5 text-[10px] font-medium ${chainBadge.className}`}
                          >
                            {chainBadge.label}
                          </span>
                        )}
                        {attention && (
                          <span className="inline-flex items-center gap-1 rounded-full border border-rose-400/50 bg-rose-500/20 px-1.5 py-0.5 text-[10px] text-rose-200">
                            <span className="size-1.5 rounded-full bg-rose-400" />
                            需关注
                          </span>
                        )}
                        <span className="tabular-nums text-[11px] text-slate-300">
                          {formatDuration(elapsed)}
                        </span>
                      </div>
                    </div>

                    <div className="flex flex-wrap items-center justify-between gap-1 text-[11px] text-slate-200">
                      <span className="font-medium">
                        {call.customer_name || '来电客户'} · {call.phone || '未知号码'}
                      </span>
                      {call.purpose && (
                        <span className="truncate text-slate-400">{call.purpose}</span>
                      )}
                    </div>

                    <div
                      data-testid={`live-call-utts-${call.call_id}`}
                      className="space-y-1 rounded-lg border border-white/10 bg-slate-950/60 p-2 text-[11px]"
                    >
                      {latestTwo.length === 0 ? (
                        <div className="text-slate-500">等待实时双轨字幕...</div>
                      ) : (
                        latestTwo.map((u) => (
                          <div key={`${u.callId}-${u.seq}-${u.channel}`} className="truncate">
                            <span
                              className={
                                u.channel === 1
                                  ? 'mr-1.5 font-medium text-emerald-300'
                                  : 'mr-1.5 font-medium text-sky-300'
                              }
                            >
                              {u.channel === 1 ? '客户' : '专员'}
                            </span>
                            <span className="text-slate-200">{u.text}</span>
                          </div>
                        ))
                      )}
                    </div>
                  </button>
                )
              })}
            </div>
          )}
        </div>

        {selectedCall && (
          <aside
            data-testid="live-wall-drawer"
            className="relative flex flex-col gap-3 overflow-hidden rounded-xl border border-sky-400/40 bg-slate-950/80 p-3.5 lg:col-span-5"
          >
            <ToneAura
              scope="panel"
              state={drawerAuraState}
              liteMode={liteMode || fallbackActive}
            />
            <div className="flex items-start justify-between gap-2 border-b border-white/10 pb-2.5">
              <div className="space-y-0.5">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="font-semibold text-white">
                    {selectedCall.customer_name || '来电客户'} · {selectedCall.phone || '未知号码'}
                  </span>
                  <span className="rounded-full border border-white/15 bg-white/5 px-2 py-0.5 text-[10px] text-slate-300">
                    {selectedCall.direction === 'inbound' ? '呼入接听中' : '外呼通话中'}
                  </span>
                  {selectedChainBadge && (
                    <span
                      data-testid="live-wall-drawer-chain"
                      className={`rounded-full border px-2 py-0.5 text-[10px] font-medium ${selectedChainBadge.className}`}
                    >
                      {selectedChainBadge.label}
                    </span>
                  )}
                </div>
                <div className="text-[11px] text-slate-400">
                  {selectedCall.dept_name || '默认总台'} · {selectedCall.seat_name || '当班专员'}
                  {selectedCall.purpose ? ` · ${selectedCall.purpose}` : ''}
                </div>
              </div>
              <button
                type="button"
                onClick={() => setSelectedCallId('')}
                className="rounded-lg border border-white/15 px-2 py-0.5 text-[11px] text-slate-300 hover:bg-white/10"
              >
                关闭详情
              </button>
            </div>

            <div
              data-testid="live-wall-drawer-transcript"
              className="max-h-56 space-y-1.5 overflow-y-auto rounded-lg border border-white/10 bg-[#0b1120] p-2.5"
            >
              {selectedUtterances.length === 0 ? (
                <div className="text-center text-[11px] text-slate-500">暂无该路通话字幕</div>
              ) : (
                selectedUtterances.map((u) => (
                  <div
                    key={`${u.callId}-${u.seq}-${u.channel}`}
                    className={`rounded-lg px-2.5 py-1.5 text-[11px] ${
                      u.channel === 1
                        ? 'border border-emerald-400/20 bg-emerald-500/10 text-emerald-100'
                        : 'border border-sky-400/20 bg-sky-500/10 text-sky-100'
                    }`}
                  >
                    <div className="mb-0.5 flex items-center justify-between text-[10px] opacity-80">
                      <span>{u.channel === 1 ? '客户原声' : u.speaker || '当班专员'}</span>
                      <span>#{u.seq}</span>
                    </div>
                    <div>{u.text}</div>
                  </div>
                ))
              )}
            </div>

            <div className="space-y-2 border-t border-white/10 pt-2.5">
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[11px] text-slate-300">实时话术指引</FieldLabel>
                <input
                  aria-label="实时话术指引"
                  value={directiveText}
                  onChange={(e) => setDirectiveText(e.target.value)}
                  className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-xs text-white outline-none focus:border-sky-400"
                />
              </Field>
              <div className="flex items-center justify-between gap-2">
                <label className="inline-flex items-center gap-1.5 text-[11px] text-slate-300">
                  <input
                    type="checkbox"
                    checked={speakNow}
                    onChange={(e) => setSpeakNow(e.target.checked)}
                    className="rounded border-white/20 bg-slate-900"
                  />
                  立即口播插话
                </label>
                <button
                  type="button"
                  disabled={steering}
                  onClick={() => void handleSteer()}
                  className="rounded-lg bg-sky-600 px-3 py-1.5 text-[11px] font-medium text-white hover:bg-sky-500 disabled:opacity-50"
                >
                  {steering ? '下发中...' : '发送指引'}
                </button>
              </div>
            </div>

            <div className="space-y-2 border-t border-white/10 pt-2.5">
              <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[11px] text-slate-300">转接方式</FieldLabel>
                  <select
                    aria-label="转接方式"
                    value={transferMode}
                    onChange={(e) => setTransferMode(e.target.value as 'seat' | 'duty_phone')}
                    className="h-9 rounded-lg border border-white/10 bg-slate-950 px-2.5 text-xs text-white"
                  >
                    <option value="seat">转接人工专席</option>
                    <option value="duty_phone">转接值班专线</option>
                  </select>
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[11px] text-slate-300">转接原因说明</FieldLabel>
                  <input
                    aria-label="转接原因说明"
                    value={transferReason}
                    onChange={(e) => setTransferReason(e.target.value)}
                    className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 text-xs text-white outline-none focus:border-sky-400"
                  />
                </Field>
              </div>
              {transferMode === 'duty_phone' && (
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[11px] text-slate-300">值班专线号码</FieldLabel>
                  <input
                    aria-label="值班专线号码"
                    value={transferTarget}
                    onChange={(e) => setTransferTarget(e.target.value)}
                    className="h-9 rounded-lg border border-white/10 bg-white/[0.04] px-3 font-mono text-xs text-white outline-none focus:border-sky-400"
                  />
                </Field>
              )}
              <div className="flex flex-wrap items-center justify-end gap-2">
                <button
                  type="button"
                  disabled={transferring}
                  onClick={() => void handleTransfer()}
                  className="rounded-lg border border-amber-400/40 bg-amber-500/15 px-3 py-1.5 text-[11px] font-medium text-amber-200 hover:bg-amber-500/25 disabled:opacity-50"
                >
                  {transferring ? '转接中...' : '发起转接'}
                </button>
                {onTakeover && (
                  <button
                    type="button"
                    disabled={takingOver}
                    onClick={() => void handleTakeover()}
                    className="rounded-lg bg-emerald-600 px-3 py-1.5 text-[11px] font-medium text-white hover:bg-emerald-500 disabled:opacity-50"
                  >
                    {takingOver ? '接管中...' : '耳麦抢单接管'}
                  </button>
                )}
              </div>
            </div>
          </aside>
        )}
      </div>
    </section>
  )
}

export default LiveWall
