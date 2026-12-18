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
import { getEntryTags, updateEntryTags } from '../lib/tags-api'
import type {
  CallTaggedEvent,
  DeptQueueStat,
  EntryTagsPayload,
  LiveCallItem,
  TagEventItem,
  TrunkLiveStat,
  UtteranceItem,
} from '../lib/types'

export interface LiveWallProps {
  onTakeover?: (call: LiveCallItem) => void | Promise<void>
  onJumpCall?: (callId: string, utteranceSeq?: number | null) => void
  pollMs?: number
}

export function formatTagActorLabel(actorKind?: string): string {
  switch (actorKind) {
    case 'postcall_auto':
      return '通话自动识别'
    case 'rule_signal':
      return '未接通规则'
    case 'dsbot_im':
      return '协同批示'
    case 'manual':
      return '人工调整'
    case 'tag_merge':
      return '标签合并'
    default:
      return '系统记录'
  }
}

function dedupeTagList(...lists: Array<string[] | undefined>): string[] {
  const seen = new Set<string>()
  const out: string[] = []
  for (const list of lists) {
    if (!list) continue
    for (const raw of list) {
      const tag = raw.trim()
      if (!tag || seen.has(tag)) continue
      seen.add(tag)
      out.push(tag)
    }
  }
  return out
}

export interface CustomerTagBadgesProps {
  tags?: string[]
  addedTags?: string[]
  candidateTags?: string[]
  onTagClick?: (tag: string) => void
  size?: 'xs' | 'sm'
}

export function CustomerTagBadges({
  tags,
  addedTags,
  candidateTags,
  onTagClick,
  size = 'xs',
}: CustomerTagBadgesProps) {
  const candidateSet = useMemo(
    () => new Set((candidateTags ?? []).map((t) => t.trim()).filter(Boolean)),
    [candidateTags],
  )
  const addedSet = useMemo(
    () => new Set((addedTags ?? []).map((t) => t.trim()).filter(Boolean)),
    [addedTags],
  )
  const merged = useMemo(
    () => dedupeTagList(tags, addedTags, candidateTags),
    [tags, addedTags, candidateTags],
  )

  if (merged.length === 0) return null

  const padCls = size === 'sm' ? 'px-2 py-0.5 text-[11px]' : 'px-1.5 py-0.5 text-[10px]'

  return (
    <div className="flex flex-wrap items-center gap-1" data-testid="customer-tag-badges">
      {merged.map((tag) => {
        const isFresh = candidateSet.has(tag)
        const isAdded = !isFresh && addedSet.has(tag)
        const styleCls = isFresh
          ? 'border-dashed border-lime-400/55 bg-[#C4F82A]/10 text-[#C4F82A]'
          : isAdded
            ? 'border-emerald-400/45 bg-emerald-500/15 text-emerald-200'
            : 'border-white/[0.16] bg-white/[0.06] text-white/85'

        const content = (
          <>
            <span>{isAdded ? `+${tag}` : tag}</span>
            {isFresh && <span className="ml-1 opacity-80">新提炼</span>}
          </>
        )

        if (onTagClick) {
          return (
            <button
              key={tag}
              type="button"
              data-testid={`tag-chip-${tag}`}
              onClick={(e) => {
                e.stopPropagation()
                onTagClick(tag)
              }}
              className={`inline-flex items-center rounded-full border font-medium transition hover:brightness-110 ${padCls} ${styleCls}`}
            >
              {content}
            </button>
          )
        }

        return (
          <span
            key={tag}
            data-testid={`tag-chip-${tag}`}
            className={`inline-flex items-center rounded-full border font-medium ${padCls} ${styleCls}`}
          >
            {content}
          </span>
        )
      })}
    </div>
  )
}

export interface CustomerTagsDrawerProps {
  entryId: string
  customerName?: string
  phone?: string
  onClose: () => void
  onJumpCall?: (callId: string, utteranceSeq?: number | null) => void
  onUpdated?: (payload: EntryTagsPayload) => void
}

function sortEventsNewestFirst(events: TagEventItem[]): TagEventItem[] {
  return [...events].sort((a, b) => {
    const ta = Date.parse(a.created_at || '')
    const tb = Date.parse(b.created_at || '')
    if (Number.isFinite(ta) && Number.isFinite(tb) && tb !== ta) {
      return tb - ta
    }
    return 0
  })
}

export function CustomerTagsDrawer({
  entryId,
  customerName,
  phone,
  onClose,
  onJumpCall,
  onUpdated,
}: CustomerTagsDrawerProps) {
  const { notify } = useAppStore()
  const [data, setData] = useState<EntryTagsPayload | null>(null)
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [errorText, setErrorText] = useState('')
  const [newTagText, setNewTagText] = useState('')

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    setErrorText('')
    void getEntryTags(entryId)
      .then((res) => {
        if (!cancelled) setData(res)
      })
      .catch((err) => {
        if (!cancelled) {
          setErrorText(formatUserError(err, '客户标签与变更记录加载失败，请稍后重试'))
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false)
      })
    return () => {
      cancelled = true
    }
  }, [entryId])

  const lockedSet = useMemo(() => new Set(data?.locked_tags ?? []), [data?.locked_tags])
  const sortedEvents = useMemo(
    () => sortEventsNewestFirst(data?.events ?? []),
    [data?.events],
  )

  const applyMutation = async (
    payload: Parameters<typeof updateEntryTags>[1],
    successTitle: string,
    successDesc: string,
  ) => {
    setSaving(true)
    setErrorText('')
    try {
      const updated = await updateEntryTags(entryId, payload)
      setData(updated)
      onUpdated?.(updated)
      notify(successTitle, successDesc, 'success')
    } catch (err) {
      const msg = formatUserError(err, '标签变更未能保存，请稍后重试')
      setErrorText(msg)
      notify('标签更新失败', msg, 'error')
    } finally {
      setSaving(false)
    }
  }

  const handleAddTag = async () => {
    const tag = newTagText.trim()
    if (!tag) {
      notify('请输入标签名称', '请先填写要添加的客户标签名称', 'error')
      return
    }
    await applyMutation(
      { add_tags: [tag], reason: '人工添加标签' },
      '标签已添加',
      `已为客户添加标签「${tag}」`,
    )
    setNewTagText('')
  }

  const handleToggleLock = async (tag: string, locked: boolean) => {
    if (locked) {
      await applyMutation(
        { unlock_tags: [tag], reason: '人工解除锁定保护' },
        '已解除标签锁定',
        `标签「${tag}」已恢复允许自动更新`,
      )
    } else {
      await applyMutation(
        { lock_tags: [tag], reason: '人工锁定保护' },
        '已开启锁定保护',
        `标签「${tag}」已锁定保护，后续自动打标不会覆盖`,
      )
    }
  }

  const handleRemoveTag = async (tag: string) => {
    await applyMutation(
      { remove_tags: [tag], reason: '人工移除标签' },
      '标签已移除',
      `已从客户档案移除标签「${tag}」`,
    )
  }

  return (
    <div
      data-testid="customer-tags-drawer-backdrop"
      className="fixed inset-0 z-50 flex justify-end bg-black/60 backdrop-blur-xs"
      onClick={onClose}
    >
      <aside
        role="dialog"
        aria-label="客户标签与变更记录"
        data-testid="customer-tags-drawer"
        onClick={(e) => e.stopPropagation()}
        className="flex h-full w-full max-w-lg flex-col gap-4 overflow-y-auto border-l border-white/[0.16] bg-[#171717] p-5 text-xs text-white/85 shadow-2xl"
      >
        <div className="flex items-start justify-between gap-3 border-b border-white/[0.09] pb-3">
          <div className="space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-sm font-semibold text-white">客户标签与变更记录</h2>
              {data?.opt_out && (
                <span className="rounded-full border border-rose-400/40 bg-rose-500/15 px-2 py-0.5 text-[10px] font-medium text-rose-200">
                  已免打扰禁呼
                </span>
              )}
            </div>
            <div className="text-[11px] text-[#9b9b9b]">
              {data?.entry_name || customerName || '客户档案'}
              {data?.phone || phone ? ` · ${data?.phone || phone}` : ''}
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.1]"
          >
            关闭
          </button>
        </div>

        {errorText && (
          <div className="rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-rose-200">
            {errorText}
          </div>
        )}

        {loading ? (
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-center text-[#9b9b9b]">
            正在加载客户标签与变更记录...
          </div>
        ) : (
          <>
            <section className="space-y-2.5 rounded-xl border border-white/[0.09] bg-white/[0.02] p-3.5">
              <div className="flex items-center justify-between">
                <h3 className="font-semibold text-white">当前生效标签（{data?.tags.length ?? 0}）</h3>
                <span className="text-[11px] text-[#9b9b9b]">锁定后的标签不受自动打标覆盖</span>
              </div>

              {(data?.tags ?? []).length === 0 ? (
                <div className="rounded-lg border border-white/[0.09] bg-[#0a0a0a]/50 px-3 py-2 text-[11px] text-[#9b9b9b]">
                  当前客户暂无标签
                </div>
              ) : (
                <div className="flex flex-wrap gap-2">
                  {(data?.tags ?? []).map((tag) => {
                    const isLocked = lockedSet.has(tag)
                    return (
                      <div
                        key={tag}
                        data-testid={`drawer-current-tag-${tag}`}
                        className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-1 text-[11px] ${
                          isLocked
                            ? 'border-amber-400/50 bg-amber-500/15 text-amber-100'
                            : 'border-white/[0.16] bg-white/[0.05] text-white'
                        }`}
                      >
                        <span className="font-medium">{tag}</span>
                        <button
                          type="button"
                          disabled={saving}
                          aria-label={isLocked ? `解锁标签 ${tag}` : `锁定保护标签 ${tag}`}
                          onClick={() => void handleToggleLock(tag, isLocked)}
                          className={`inline-flex items-center gap-1 rounded-full px-1.5 py-0.5 text-[10px] transition disabled:opacity-50 ${
                            isLocked
                              ? 'bg-amber-500/25 text-amber-200 hover:bg-amber-500/35'
                              : 'bg-white/10 text-[#c4c4c4] hover:bg-white/20'
                          }`}
                        >
                          <svg
                            viewBox="0 0 16 16"
                            className="size-3"
                            fill="none"
                            stroke="currentColor"
                            strokeWidth="1.5"
                            aria-hidden="true"
                          >
                            {isLocked ? (
                              <>
                                <rect x="3.5" y="7" width="9" height="6.5" rx="1.5" />
                                <path d="M5.5 7V5a2.5 2.5 0 0 1 5 0v2" />
                              </>
                            ) : (
                              <>
                                <rect x="3.5" y="7" width="9" height="6.5" rx="1.5" />
                                <path d="M5.5 7V5a2.5 2.5 0 0 1 4.7-1.2" />
                              </>
                            )}
                          </svg>
                          <span>{isLocked ? '已锁定保护' : '锁定保护'}</span>
                        </button>
                        <button
                          type="button"
                          disabled={saving || isLocked}
                          aria-label={`移除标签 ${tag}`}
                          onClick={() => void handleRemoveTag(tag)}
                          className="rounded-full px-1 text-[#9b9b9b] hover:bg-rose-500/20 hover:text-rose-200 disabled:cursor-not-allowed disabled:opacity-35"
                        >
                          ×
                        </button>
                      </div>
                    )
                  })}
                </div>
              )}

              <div className="flex items-end gap-2 border-t border-white/[0.09] pt-2.5">
                <Field className="flex min-w-0 flex-1 flex-col gap-1">
                  <FieldLabel className="text-[11px] text-[#c4c4c4]">新增客户标签</FieldLabel>
                  <input
                    aria-label="新增客户标签"
                    value={newTagText}
                    onChange={(e) => setNewTagText(e.target.value)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        e.preventDefault()
                        void handleAddTag()
                      }
                    }}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>
                <button
                  type="button"
                  disabled={saving}
                  onClick={() => void handleAddTag()}
                  className="h-9 shrink-0 rounded-lg bg-[#81ff07] px-3 font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                >
                  添加标签
                </button>
              </div>
            </section>

            <section className="space-y-2.5">
              <div className="flex items-center justify-between">
                <h3 className="font-semibold text-white">标签变更时间轴（{sortedEvents.length}）</h3>
                <span className="text-[11px] text-[#9b9b9b]">按时间倒序排列</span>
              </div>

              {sortedEvents.length === 0 ? (
                <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-center text-[#9b9b9b]">
                  暂无客户标签变更记录
                </div>
              ) : (
                <ol className="space-y-2.5" data-testid="customer-tags-timeline">
                  {sortedEvents.map((ev) => (
                    <li
                      key={ev.id}
                      data-testid={`tag-event-${ev.id}`}
                      className="space-y-2 rounded-xl border border-white/[0.09] bg-white/[0.03] p-3"
                    >
                      <div className="flex flex-wrap items-center justify-between gap-2">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span className="rounded-full border border-sky-400/35 bg-[#81ff07]/10 px-2 py-0.5 text-[10px] font-medium text-[#c4c4c4]">
                            {formatTagActorLabel(ev.actor_kind)}
                          </span>
                          {ev.actor_name && (
                            <span className="text-[11px] text-[#c4c4c4]">{ev.actor_name}</span>
                          )}
                        </div>
                        <span className="font-mono text-[10px] text-[#9b9b9b]">{ev.created_at}</span>
                      </div>

                      <div className="flex flex-wrap items-center gap-1.5">
                        {(ev.added_tags ?? []).map((t) => (
                          <span
                            key={`add-${t}`}
                            className="rounded-full border border-emerald-400/40 bg-emerald-500/15 px-2 py-0.5 text-[11px] font-medium text-emerald-200"
                          >
                            +{t}
                          </span>
                        ))}
                        {(ev.replaced_tags ?? []).map((r, idx) => (
                          <span
                            key={`rep-${idx}-${r.old}-${r.new}`}
                            className="inline-flex items-center gap-1 rounded-full border border-amber-400/40 bg-amber-500/15 px-2 py-0.5 text-[11px] font-medium text-amber-200"
                          >
                            <span>+{r.new}</span>
                            <span className="text-amber-100/80">替换：{r.old}</span>
                          </span>
                        ))}
                        {(ev.removed_tags ?? []).map((t) => (
                          <span
                            key={`rm-${t}`}
                            className="rounded-full border border-rose-400/40 bg-rose-500/15 px-2 py-0.5 text-[11px] font-medium text-rose-200"
                          >
                            移除：{t}
                          </span>
                        ))}
                      </div>

                      {ev.quote && (
                        <blockquote className="rounded-lg border border-white/[0.09] bg-white/[0.04] px-2.5 py-2 text-[11px] text-white/85">
                          <div className="mb-0.5 text-[10px] text-emerald-300">
                            客户原话{typeof ev.utterance_seq === 'number' ? ` · 第 ${ev.utterance_seq} 句` : ''}
                          </div>
                          <div>“{ev.quote}”</div>
                        </blockquote>
                      )}

                      {ev.reason && <div className="text-[11px] text-[#9b9b9b]">说明：{ev.reason}</div>}

                      {ev.call_id && onJumpCall && (
                        <div className="flex justify-end pt-0.5">
                          <button
                            type="button"
                            onClick={() => onJumpCall(ev.call_id!, ev.utterance_seq)}
                            className="rounded-lg border border-emerald-400/40 bg-emerald-500/15 px-2.5 py-1 text-[11px] font-medium text-emerald-200 hover:bg-emerald-500/25"
                          >
                            跳听原声与通话记录
                          </button>
                        </div>
                      )}
                    </li>
                  ))}
                </ol>
              )}
            </section>
          </>
        )}
      </aside>
    </div>
  )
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

export function LiveWall({ onTakeover, onJumpCall, pollMs = 5000 }: LiveWallProps) {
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
  const [taggedByCall, setTaggedByCall] = useState<Record<string, CallTaggedEvent>>({})
  const [tagDrawerTarget, setTagDrawerTarget] = useState<{
    entryId: string
    customerName?: string
    phone?: string
  } | null>(null)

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

  useEffect(() => {
    const onCallTagged = (raw: unknown) => {
      if (!raw || typeof raw !== 'object') return
      const rec = raw as Record<string, unknown>
      const payload = (rec.payload && typeof rec.payload === 'object' ? rec.payload : rec) as CallTaggedEvent
      const cid = (payload.call_id ?? '').trim()
      if (!cid) return
      setTaggedByCall((prev) => ({ ...prev, [cid]: payload }))
    }
    const cleanups: Array<() => void> = []
    if (typeof window !== 'undefined') {
      const onEvt = window.runtime?.EventsOn
      if (onEvt) {
        const off = onEvt('call.tagged', onCallTagged)
        if (off) cleanups.push(off)
      }
      const handleDom = (e: Event) => onCallTagged((e as CustomEvent).detail)
      for (const evtName of ['call.tagged', 'tone:call.tagged']) {
        window.addEventListener(evtName, handleDom)
        cleanups.push(() => window.removeEventListener(evtName, handleDom))
      }
    }
    return () => {
      for (const fn of cleanups) fn()
    }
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
        entry_id: live.entry_id || prev?.entry_id,
        direction: live.direction || prev?.direction || 'inbound',
        dept_id: live.dept_id || prev?.dept_id,
        dept_name: live.dept_name || prev?.dept_name,
        seat_name: live.seat_name || prev?.seat_name,
        customer_name: live.customer_name || prev?.customer_name,
        phone: live.phone || prev?.phone || '',
        purpose: live.purpose || prev?.purpose,
        started_at: live.started_at || prev?.started_at,
        duration_sec: live.duration_sec || prev?.duration_sec || 0,
        tags: live.tags ?? prev?.tags,
        added_tags: live.added_tags ?? prev?.added_tags,
        candidate_tags: live.candidate_tags ?? prev?.candidate_tags,
        guard_hits: live.guard_hits ?? prev?.guard_hits,
        needs_attention: live.needs_attention ?? prev?.needs_attention,
        last_utterances: mergeCallUtterances(cid, prev?.last_utterances, callUtterances[cid] ?? live.last_utterances),
      })
    }
    for (const [cid, item] of byId.entries()) {
      const liveList = callUtterances[cid]
      const tagged = taggedByCall[cid]
      if ((liveList && liveList.length > 0) || tagged) {
        byId.set(cid, {
          ...item,
          entry_id: item.entry_id || tagged?.entry_id,
          tags: tagged?.tags ?? item.tags,
          added_tags: tagged?.added_tags ?? item.added_tags,
          candidate_tags: tagged?.candidate_tags ?? item.candidate_tags,
          last_utterances:
            liveList && liveList.length > 0
              ? mergeCallUtterances(cid, item.last_utterances, liveList)
              : item.last_utterances,
        })
      }
    }
    return Array.from(byId.values())
  }, [snapCalls, activeCalls, callUtterances, taggedByCall])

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
      className="space-y-3 rounded-2xl border border-white/[0.09] bg-[#171717] p-4 text-xs"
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
          className="rounded-lg border border-white/[0.16] bg-white/[0.04] px-2.5 py-1 text-[11px] text-white/85 hover:bg-white/[0.1] disabled:opacity-50"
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
        <div className="text-[11px] font-medium text-[#c4c4c4]">外线中继双向车道占用</div>
        {trunks.length === 0 ? (
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] px-3 py-2 text-[11px] text-[#9b9b9b]">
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
                  className="space-y-1.5 rounded-xl border border-white/[0.09] bg-[#0a0a0a]/50 p-2.5"
                >
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="font-medium text-white">{t.name || t.trunk_id}</span>
                    <span className="tabular-nums text-[11px] text-[#c4c4c4]">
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
        <div className="text-[11px] font-medium text-[#c4c4c4]">部门队列实时水位与调度控制</div>
        {queues.length === 0 ? (
          <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] px-3 py-2 text-[11px] text-[#9b9b9b]">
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
                      : 'border-white/[0.09] bg-white/[0.03]'
                  }`}
                >
                  <span
                    className={`size-2 rounded-full ${q.paused ? 'bg-amber-400' : 'bg-emerald-400'}`}
                  />
                  <span className="font-medium text-white">
                    {q.dept_name || q.dept_id || q.queue_key}
                  </span>
                  <span className="tabular-nums text-[11px] text-[#c4c4c4]">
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
      <div className="flex flex-wrap items-center gap-1.5 border-t border-white/[0.09] pt-3">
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
                ? 'bg-[#81ff07] font-semibold text-black'
                : 'border border-white/[0.09] bg-white/[0.03] text-[#c4c4c4] hover:bg-white/[0.08]'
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
            <div className="rounded-xl border border-white/[0.09] bg-white/[0.02] p-4 text-center text-[#9b9b9b]">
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
                  <div
                    key={call.call_id}
                    role="button"
                    tabIndex={0}
                    data-testid={`live-call-card-${call.call_id}`}
                    onClick={() => setSelectedCallId(call.call_id)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter' || e.key === ' ') {
                        e.preventDefault()
                        setSelectedCallId(call.call_id)
                      }
                    }}
                    className={`flex cursor-pointer flex-col gap-2 rounded-xl border p-3 text-left transition ${
                      isSelected
                        ? 'border-sky-400/70 bg-[#81ff07]/10'
                        : attention
                          ? 'border-amber-400/50 bg-amber-500/10 hover:bg-amber-500/15'
                          : 'border-white/[0.09] bg-white/[0.03] hover:bg-white/[0.06]'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-1.5">
                        <span
                          className={`rounded-full px-2 py-0.5 text-[10px] font-medium ${
                            call.direction === 'inbound'
                              ? 'border border-emerald-400/40 bg-emerald-500/15 text-emerald-200'
                              : 'border border-[#81ff07]/40 bg-[#81ff07]/10 text-[#c4c4c4]'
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
                        <span className="tabular-nums text-[11px] text-[#c4c4c4]">
                          {formatDuration(elapsed)}
                        </span>
                      </div>
                    </div>

                    <div className="flex flex-wrap items-center justify-between gap-1 text-[11px] text-white/85">
                      <span className="font-medium">
                        {call.customer_name || '来电客户'} · {call.phone || '未知号码'}
                      </span>
                      {call.purpose && (
                        <span className="truncate text-[#9b9b9b]">{call.purpose}</span>
                      )}
                    </div>

                    {((call.tags?.length ?? 0) > 0 ||
                      (call.added_tags?.length ?? 0) > 0 ||
                      (call.candidate_tags?.length ?? 0) > 0) && (
                      <CustomerTagBadges
                        tags={call.tags}
                        addedTags={call.added_tags}
                        candidateTags={call.candidate_tags}
                        onTagClick={
                          call.entry_id
                            ? () =>
                                setTagDrawerTarget({
                                  entryId: call.entry_id!,
                                  customerName: call.customer_name,
                                  phone: call.phone,
                                })
                            : undefined
                        }
                      />
                    )}

                    <div
                      data-testid={`live-call-utts-${call.call_id}`}
                      className="space-y-1 rounded-lg border border-white/[0.09] bg-white/[0.04] p-2 text-[11px]"
                    >
                      {latestTwo.length === 0 ? (
                        <div className="text-[#737373]">等待实时双轨字幕...</div>
                      ) : (
                        latestTwo.map((u) => (
                          <div key={`${u.callId}-${u.seq}-${u.channel}`} className="truncate">
                            <span
                              className={
                                u.channel === 1
                                  ? 'mr-1.5 font-medium text-emerald-300'
                                  : 'mr-1.5 font-medium text-[#81ff07]'
                              }
                            >
                              {u.channel === 1 ? '客户' : '专员'}
                            </span>
                            <span className="text-white/85">{u.text}</span>
                          </div>
                        ))
                      )}
                    </div>
                  </div>
                )
              })}
            </div>
          )}
        </div>

        {selectedCall && (
          <aside
            data-testid="live-wall-drawer"
            className="relative flex flex-col gap-3 overflow-hidden rounded-xl border border-[#81ff07]/40 bg-[#0a0a0a]/90 p-3.5 lg:col-span-5"
          >
            <ToneAura
              scope="panel"
              state={drawerAuraState}
              liteMode={liteMode || fallbackActive}
            />
            <div className="flex items-start justify-between gap-2 border-b border-white/[0.09] pb-2.5">
              <div className="space-y-0.5">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="font-semibold text-white">
                    {selectedCall.customer_name || '来电客户'} · {selectedCall.phone || '未知号码'}
                  </span>
                  <span className="rounded-full border border-white/[0.16] bg-white/5 px-2 py-0.5 text-[10px] text-[#c4c4c4]">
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
                <div className="text-[11px] text-[#9b9b9b]">
                  {selectedCall.dept_name || '默认总台'} · {selectedCall.seat_name || '当班专员'}
                  {selectedCall.purpose ? ` · ${selectedCall.purpose}` : ''}
                </div>
                {(((selectedCall.tags?.length ?? 0) > 0 ||
                  (selectedCall.added_tags?.length ?? 0) > 0 ||
                  (selectedCall.candidate_tags?.length ?? 0) > 0) ||
                  selectedCall.entry_id) && (
                  <div className="flex flex-wrap items-center gap-1.5 pt-1">
                    <CustomerTagBadges
                      tags={selectedCall.tags}
                      addedTags={selectedCall.added_tags}
                      candidateTags={selectedCall.candidate_tags}
                      onTagClick={
                        selectedCall.entry_id
                          ? () =>
                              setTagDrawerTarget({
                                entryId: selectedCall.entry_id!,
                                customerName: selectedCall.customer_name,
                                phone: selectedCall.phone,
                              })
                          : undefined
                      }
                    />
                    {selectedCall.entry_id && (
                      <button
                        type="button"
                        onClick={() =>
                          setTagDrawerTarget({
                            entryId: selectedCall.entry_id!,
                            customerName: selectedCall.customer_name,
                            phone: selectedCall.phone,
                          })
                        }
                        className="rounded-lg border border-sky-400/35 bg-[#81ff07]/10 px-2 py-0.5 text-[10px] font-medium text-[#c4c4c4] hover:brightness-105/20"
                      >
                        查看标签记录
                      </button>
                    )}
                  </div>
                )}
              </div>
              <button
                type="button"
                onClick={() => setSelectedCallId('')}
                className="rounded-lg border border-white/[0.16] px-2 py-0.5 text-[11px] text-[#c4c4c4] hover:bg-white/10"
              >
                关闭详情
              </button>
            </div>

            <div
              data-testid="live-wall-drawer-transcript"
              className="max-h-56 space-y-1.5 overflow-y-auto rounded-lg border border-white/[0.09] bg-[#171717] p-2.5"
            >
              {selectedUtterances.length === 0 ? (
                <div className="text-center text-[11px] text-[#737373]">暂无该路通话字幕</div>
              ) : (
                selectedUtterances.map((u) => (
                  <div
                    key={`${u.callId}-${u.seq}-${u.channel}`}
                    className={`rounded-lg px-2.5 py-1.5 text-[11px] ${
                      u.channel === 1
                        ? 'border border-emerald-400/20 bg-emerald-500/10 text-emerald-100'
                        : 'border border-[#81ff07]/40 bg-[#81ff07]/10 text-black font-semibold'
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

            <div className="space-y-2 border-t border-white/[0.09] pt-2.5">
              <Field className="flex flex-col gap-1">
                <FieldLabel className="text-[11px] text-[#c4c4c4]">实时话术指引</FieldLabel>
                <input
                  aria-label="实时话术指引"
                  value={directiveText}
                  onChange={(e) => setDirectiveText(e.target.value)}
                  className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                />
              </Field>
              <div className="flex items-center justify-between gap-2">
                <label className="inline-flex items-center gap-1.5 text-[11px] text-[#c4c4c4]">
                  <input
                    type="checkbox"
                    checked={speakNow}
                    onChange={(e) => setSpeakNow(e.target.checked)}
                    className="rounded border-white/20 bg-[#171717]"
                  />
                  立即口播插话
                </label>
                <button
                  type="button"
                  disabled={steering}
                  onClick={() => void handleSteer()}
                  className="rounded-lg bg-[#81ff07] px-3 py-1.5 text-[11px] font-medium text-black font-semibold hover:brightness-105 disabled:opacity-50"
                >
                  {steering ? '下发中...' : '发送指引'}
                </button>
              </div>
            </div>

            <div className="space-y-2 border-t border-white/[0.09] pt-2.5">
              <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[11px] text-[#c4c4c4]">转接方式</FieldLabel>
                  <select
                    aria-label="转接方式"
                    value={transferMode}
                    onChange={(e) => setTransferMode(e.target.value as 'seat' | 'duty_phone')}
                    className="h-9 rounded-lg border border-white/[0.09] bg-[#0a0a0a] px-2.5 text-xs text-white"
                  >
                    <option value="seat">转接人工专席</option>
                    <option value="duty_phone">转接值班专线</option>
                  </select>
                </Field>
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[11px] text-[#c4c4c4]">转接原因说明</FieldLabel>
                  <input
                    aria-label="转接原因说明"
                    value={transferReason}
                    onChange={(e) => setTransferReason(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
                  />
                </Field>
              </div>
              {transferMode === 'duty_phone' && (
                <Field className="flex flex-col gap-1">
                  <FieldLabel className="text-[11px] text-[#c4c4c4]">值班专线号码</FieldLabel>
                  <input
                    aria-label="值班专线号码"
                    value={transferTarget}
                    onChange={(e) => setTransferTarget(e.target.value)}
                    className="h-9 rounded-lg border border-white/[0.09] bg-white/[0.04] px-3 font-mono text-xs text-white outline-none focus:border-[#81ff07] focus:shadow-[0_0_0_1px_rgba(129,255,7,0.28)]"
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

      {tagDrawerTarget && (
        <CustomerTagsDrawer
          entryId={tagDrawerTarget.entryId}
          customerName={tagDrawerTarget.customerName}
          phone={tagDrawerTarget.phone}
          onClose={() => setTagDrawerTarget(null)}
          onJumpCall={(callId, utteranceSeq) => {
            setTagDrawerTarget(null)
            onJumpCall?.(callId, utteranceSeq)
          }}
          onUpdated={(updated) => {
            setSnapCalls((prev) =>
              prev.map((c) =>
                c.entry_id === updated.entry_id ? { ...c, tags: updated.tags } : c,
              ),
            )
          }}
        />
      )}
    </section>
  )
}

export default LiveWall
